package project

// Port of Project/functions/compileFiles.ts, checkRojoConfig.ts, checkFileName.ts,
// createNodeModulesPathMapping.ts and Project/preEmitDiagnostics/fileUsesCommentDirectives.ts.
//
// roblox-ts transforms the files one after the other with a single checker. goblox transforms them in
// parallel, one goroutine per checker of the program (each with its own MultiTransformState and
// MacroManager, since types and merged symbols belong to one checker), then replays the per-file
// results in file order so the reported diagnostics and written files match the sequential build.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/checker"
	"github.com/microsoft/typescript-go/internal/compiler"
	"github.com/microsoft/typescript-go/internal/core"
	tsdiagnostics "github.com/microsoft/typescript-go/internal/diagnostics"
	"github.com/microsoft/typescript-go/internal/execute/incremental"
	"github.com/microsoft/typescript-go/internal/json"
	"github.com/microsoft/typescript-go/internal/printer"
	"github.com/microsoft/typescript-go/internal/roblox/diagnostics"
	"github.com/microsoft/typescript-go/internal/roblox/luau"
	"github.com/microsoft/typescript-go/internal/roblox/nodepath"
	"github.com/microsoft/typescript-go/internal/roblox/rojo"
	"github.com/microsoft/typescript-go/internal/roblox/transform"
	"github.com/microsoft/typescript-go/internal/tspath"
	"github.com/microsoft/typescript-go/internal/vfs"
	"github.com/microsoft/typescript-go/internal/vfs/cachedvfs"
)

// EmitResult is ts.EmitResult, plus the files whose transform panicked.
type EmitResult struct {
	EmitSkipped bool
	// Fatal means ProjectBuild's constructor threw these diagnostics, so the CLI logs them as a LoggableError
	// instead of passing them to its diagnostic reporter.
	Fatal        bool
	Diagnostics  []*ast.Diagnostic
	EmittedFiles []string
	// Panics maps the file name of every file whose transform panicked (an unported stub or an internal
	// error) to the panic value and stack. Those files also get an error diagnostic.
	Panics map[string]string
	// needsPrintedPositions: see compileFilesPrinting
	needsPrintedPositions bool
	// rojoConfigFiles are the Rojo project files the resolver read (see BuildOptions.Watch)
	rojoConfigFiles []string
}

// FILENAME_WARNINGS is Shared/constants.ts FILENAME_WARNINGS.
var FILENAME_WARNINGS = func() map[string]string {
	m := map[string]string{}
	for _, scriptType := range []string{".server", ".client", ""} {
		for _, fileType := range []string{".ts", ".tsx", ".d.ts"} {
			m["init"+scriptType+fileType] = "index" + scriptType + fileType
		}
	}
	return m
}()

func checkFileName(filePath string) {
	baseName := nodepath.Basename(filePath)
	if nameWarning, ok := FILENAME_WARNINGS[baseName]; ok {
		transform.DiagnosticService.AddDiagnostic(diagnostics.Errors.IncorrectFileName(baseName, nameWarning, filePath))
	}
}

func checkRojoConfig(data *transform.ProjectData, rojoResolver *rojo.RojoResolver, rootDirs []string, inputFileNames []string, pathTranslator *rojo.PathTranslator) {
	if data.RojoConfigPath != "" {
		// inspect all inputs, including imports, independently of the files changed in this build
		var inputs []string
		for _, fileName := range inputFileNames {
			for _, rootDir := range rootDirs {
				if transform.IsPathDescendantOf(fileName, rootDir) {
					inputs = append(inputs, fileName)
					break
				}
			}
		}
		for _, partition := range rojoResolver.GetPartitions() {
			// only flag partitions that would sync compiler input
			for _, fileName := range inputs {
				if transform.IsPathDescendantOf(fileName, partition.FsPath) {
					rojoConfigDir := nodepath.Dirname(data.RojoConfigPath)
					outPath := pathTranslator.GetOutputPath(partition.FsPath)

					inputPath := nodepath.Relative(rojoConfigDir, partition.FsPath)
					suggestedPath := nodepath.Relative(rojoConfigDir, outPath)
					transform.DiagnosticService.AddDiagnostic(diagnostics.Errors.RojoPathInSrc(inputPath, suggestedPath))
					break
				}
			}
		}
	}
}

func createNodeModulesPathMapping(fs vfs.FS, typeRoots []string) map[string]string {
	nodeModulesPathMapping := map[string]string{}
	// go through each org
	for _, scopePath := range typeRoots {
		if !fs.DirectoryExists(scopePath) {
			continue
		}
		// map module paths
		entries := fs.GetAccessibleEntries(scopePath)
		for _, pkgName := range append(entries.Directories, entries.Files...) {
			pkgPath := nodepath.Join(scopePath, pkgName)
			pkgJsonPath := nodepath.Join(pkgPath, "package.json")
			text, ok := fs.ReadFile(pkgJsonPath)
			if !ok {
				continue
			}
			var pkgJson struct {
				Main    *string `json:"main,case:ignore"`
				Typings *string `json:"typings,case:ignore"`
				Types   *string `json:"types,case:ignore"`
			}
			if json.Unmarshal([]byte(text), &pkgJson, json.AllowDuplicateNames(true)) != nil {
				continue
			}
			// both "types" and "typings" are valid
			typesPath := "index.d.ts"
			if pkgJson.Types != nil {
				typesPath = *pkgJson.Types
			} else if pkgJson.Typings != nil {
				typesPath = *pkgJson.Typings
			}
			if pkgJson.Main != nil && *pkgJson.Main != "" {
				key := tspath.GetCanonicalFileName(nodepath.Resolve(pkgPath, typesPath), fs.UseCaseSensitiveFileNames())
				nodeModulesPathMapping[key] = nodepath.Resolve(pkgPath, *pkgJson.Main)
			}
		}
	}
	return nodeModulesPathMapping
}

func fileUsesCommentDirectives(data *transform.ProjectData, sourceFile *ast.SourceFile) []*ast.Diagnostic {
	if data.ProjectOptions.AllowCommentDirectives {
		return nil
	}

	var result []*ast.Diagnostic

	for _, commentDirective := range sourceFile.CommentDirectives {
		result = append(result, diagnostics.Errors.NoCommentDirectives.CreateWithRange(sourceFile, commentDirective.Loc))
	}

	for _, pragma := range sourceFile.Pragmas {
		if pragma.Name == "ts-nocheck" {
			result = append(result, diagnostics.Errors.NoCommentDirectives.CreateWithRange(sourceFile, pragma.TextRange))
		}
	}

	return result
}

func getCustomPreEmitDiagnostics(data *transform.ProjectData, sourceFile *ast.SourceFile) []*ast.Diagnostic {
	return fileUsesCommentDirectives(data, sourceFile)
}

func inferProjectType(data *transform.ProjectData, rojoResolver *rojo.RojoResolver) transform.ProjectType {
	if data.IsPackage {
		return transform.ProjectTypePackage
	} else if rojoResolver.IsGame {
		return transform.ProjectTypeGame
	}
	return transform.ProjectTypeModel
}

func emitResultFailure(messageText string) *EmitResult {
	return &EmitResult{
		EmitSkipped: true,
		Diagnostics: []*ast.Diagnostic{diagnostics.CreateTextDiagnostic(messageText, tsdiagnostics.CategoryError)},
	}
}

func getRootDirs(compilerOptions *core.CompilerOptions) []string {
	if compilerOptions.RootDir != "" {
		return []string{compilerOptions.RootDir}
	}
	return compilerOptions.RootDirs
}

// fileResult is what the parallel phase computes for one file.
type fileResult struct {
	preEmitDiagnostics   []*ast.Diagnostic
	proxyDiagnostics     []*ast.Diagnostic
	customDiagnostics    []*ast.Diagnostic
	transformDiagnostics []*ast.Diagnostic
	source               string
	panic                string
}

func checkerWaveLimits(numFiles int) (waveFiles int, waveTypes uint32) {
	if numFiles < 150 {
		return 0, 0
	}
	waveFiles = 150
	if raw := os.Getenv("GOBLOX_CHECKER_WAVE"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			waveFiles = n
		}
	}
	if waveFiles <= 0 {
		return 0, 0
	}
	waveTypes = 0
	if raw := os.Getenv("GOBLOX_CHECKER_TYPES"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			waveTypes = uint32(n)
		}
	}
	return waveFiles, waveTypes
}

// astEvictor tracks remaining direct importers of each SourceFile in proxyFiles so finished files
// that no remaining file can transitively import have their AST, text, and binder data released
// at synchronized wave barriers during checkAndTransformFiles.
type astEvictor struct {
	files        []*ast.SourceFile
	deps         [][]int
	remImporters []int
	done         []bool
	evicted      []bool
	pin          []bool
	rank         []int
	fileSize     []int
	canDrop      func(*ast.SourceFile) bool
	stopped      bool
	evictedAny   bool
}

func hasReExportStatement(sf *ast.SourceFile) bool {
	if sf.Statements == nil {
		return false
	}
	for _, stmt := range sf.Statements.Nodes {
		if stmt.Kind == ast.KindExportDeclaration || stmt.Kind == ast.KindExportAssignment {
			return true
		}
	}
	return false
}

func newAstEvictor(program *compiler.Program, files []*ast.SourceFile, canDrop func(*ast.SourceFile) bool) *astEvictor {
	n := len(files)
	e := &astEvictor{
		files:        files,
		deps:         make([][]int, n),
		remImporters: make([]int, n),
		done:         make([]bool, n),
		evicted:      make([]bool, n),
		pin:          make([]bool, n),
		rank:         make([]int, n),
		fileSize:     make([]int, n),
		canDrop:      canDrop,
	}
	idxByPath := make(map[tspath.Path]int, n)
	for i, sf := range files {
		idxByPath[sf.Path()] = i
		e.fileSize[i] = len(sf.Text())
		if sf.IsDeclarationFile ||
			incremental.AffectsGlobalScope(sf) ||
			!ast.IsExternalOrCommonJSModule(sf) ||
			len(sf.PatternAmbientModules) > 0 ||
			len(sf.ModuleAugmentations) > 0 ||
			len(sf.GlobalExports) > 0 ||
			hasReExportStatement(sf) {
			e.pin[i] = true
		}
	}
	resolved := program.GetResolvedModules()
	for i, sf := range files {
		seen := map[int]bool{}
		addDep := func(target *ast.SourceFile) {
			if target == nil {
				return
			}
			if j, ok := idxByPath[target.Path()]; ok && j != i && !seen[j] {
				seen[j] = true
				e.deps[i] = append(e.deps[i], j)
				e.remImporters[j]++
			}
		}
		if mods := resolved[sf.Path()]; len(mods) > 0 {
			for _, res := range mods {
				if res == nil || !res.IsResolved() {
					continue
				}
				addDep(program.GetSourceFileForResolvedModule(res.ResolvedFileName))
			}
		}
		for _, ref := range sf.ReferencedFiles {
			if ref != nil && ref.FileName != "" {
				resolvedPath := tspath.ResolvePath(tspath.GetDirectoryPath(sf.FileName()), ref.FileName)
				addDep(program.GetSourceFile(resolvedPath))
			}
		}
	}
	// Compute reverse-topological rank (0 = leaf/zero importers, higher = shared base) so waves
	// process and evict high-level files before shared bases.
	remCopy := slices.Clone(e.remImporters)
	curRank := 0
	var frontier []int
	for i := range n {
		if remCopy[i] == 0 {
			frontier = append(frontier, i)
		}
	}
	ranked := make([]bool, n)
	for len(frontier) > 0 {
		var next []int
		for _, i := range frontier {
			if ranked[i] {
				continue
			}
			ranked[i] = true
			e.rank[i] = curRank
			for _, d := range e.deps[i] {
				remCopy[d]--
				if remCopy[d] == 0 && !ranked[d] {
					next = append(next, d)
				}
			}
		}
		curRank++
		frontier = next
	}
	for i := range n {
		if !ranked[i] {
			e.rank[i] = curRank
		}
	}
	return e
}

func (e *astEvictor) sortIndices(indices []int) {
	slices.SortFunc(indices, func(a, b int) int {
		if e.rank[a] != e.rank[b] {
			return e.rank[a] - e.rank[b]
		}
		return e.fileSize[b] - e.fileSize[a]
	})
}

// evictWave runs single-threaded at a wave barrier when no checkers are alive.
func (e *astEvictor) evictWave(wave []int, results []*fileResult) {
	if e.stopped {
		return
	}
	for _, i := range wave {
		res := results[i]
		if res == nil || res.panic != "" || hasErrors(res.preEmitDiagnostics) || hasErrors(res.transformDiagnostics) {
			e.stopped = true
			return
		}
	}
	var queue []int
	for _, i := range wave {
		e.done[i] = true
		if e.remImporters[i] == 0 && !e.evicted[i] {
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		if e.evicted[curr] {
			continue
		}
		e.evicted[curr] = true
		if !e.pin[curr] && (e.canDrop == nil || e.canDrop(e.files[curr])) {
			e.files[curr].DropBodyAndBinder()
			e.evictedAny = true
		}
		for _, d := range e.deps[curr] {
			e.remImporters[d]--
			if e.remImporters[d] == 0 && e.done[d] && !e.evicted[d] {
				queue = append(queue, d)
			}
		}
	}
}

// checkAndTransformFiles type-checks, transforms, renders, and (when incremental) computes the builder
// signature of each file back-to-back on its assigned checker goroutine. Fusing the passes lets
// transformSourceFile and builder-signature emit reuse the expression types recorded during
// checkSourceFile while they are hot, and prunes per-file control-flow caches right after each file.
// On large builds (>=150 files), each worker uses standalone checkers recycled every wave so peak live
// checker memory stays bounded instead of growing linearly across hundreds of files.
func checkAndTransformFiles(
	ctx context.Context,
	proxyProgram *compiler.Program,
	data *transform.ProjectData,
	configDiagnostics []*ast.Diagnostic,
	globalDiagnostics []*ast.Diagnostic,
	inc *incrementalBuild,
	evictor *astEvictor,
	checkTime *atomic.Int64,
	transformTime *atomic.Int64,
	renderTime *atomic.Int64,
	newState func(c *checker.Checker, services *transform.TransformServices, mts *transform.MultiTransformState, file *ast.SourceFile) *transform.TransformState,
	files []*ast.SourceFile,
	results []*fileResult,
) {
	waveFiles, waveTypes := checkerWaveLimits(len(files))
	options := proxyProgram.Options()
	newLine := options.NewLine.GetNewLineCharacter()

	processOne := func(c *checker.Checker, services **transform.TransformServices, servicesInit *bool, servicesPanic *string, multiTransformState *transform.MultiTransformState, sigWriter printer.EmitTextWriter, i int) {
		file := files[i]

		checkStart := time.Now()
		c.BeginRecordExpressionTypes()
		sem := proxyProgram.GetBindAndCheckDiagnosticsWithChecker(ctx, c, file)
		var diags []*ast.Diagnostic
		diags = append(diags, configDiagnostics...)
		diags = append(diags, proxyProgram.GetSyntacticDiagnostics(ctx, file)...)
		diags = append(diags, globalDiagnostics...)
		diags = append(diags, compiler.FilterNoEmitSemanticDiagnostics(sem, options)...)
		diags = append(diags, proxyProgram.GetIncludeProcessorDiagnostics(file)...)
		proxyDiagnostics := FilterCompatDiagnostics(compiler.SortAndDeduplicateDiagnostics(diags))
		customDiagnostics := getCustomPreEmitDiagnostics(data, file)
		checkTime.Add(int64(time.Since(checkStart)))

		result := &fileResult{
			preEmitDiagnostics: append(slices.Clip(proxyDiagnostics), customDiagnostics...),
			proxyDiagnostics:   proxyDiagnostics,
			customDiagnostics:  customDiagnostics,
		}
		results[i] = result

		if hasErrors(result.preEmitDiagnostics) {
			c.ClearExpressionTypeCache()
			c.PruneFileTransientCaches()
			return
		}

		if !*servicesInit {
			*servicesInit = true
			func() {
				defer func() {
					if r := recover(); r != nil {
						*servicesPanic = panicValueMessage(r)
					}
				}()
				*services = transform.CreateTransformServices(c)
			}()
		}
		if *servicesPanic != "" {
			result.panic = *servicesPanic
			c.ClearExpressionTypeCache()
			c.PruneFileTransientCaches()
			return
		}

		c.EnableExpressionTypeCache()
		tStart := time.Now()
		func() {
			defer func() {
				if r := recover(); r != nil {
					result.panic = panicValueMessage(r)
				}
			}()
			state := newState(c, *services, multiTransformState, file)
			luauAST := transform.TransformSourceFile(state, file)
			result.transformDiagnostics = transform.DiagnosticService.TakeFileDiagnostics(file)
			if !hasErrors(result.transformDiagnostics) {
				renderStart := time.Now()
				result.source = luau.RenderAST(luauAST)
				renderTime.Add(int64(time.Since(renderStart)))
			}
		}()
		transformTime.Add(int64(time.Since(tStart)))
		if result.panic != "" {
			// drop the partial diagnostics of a failed transform
			transform.DiagnosticService.TakeFileDiagnostics(file)
		} else if sigWriter != nil && !hasErrors(result.transformDiagnostics) {
			inc.proxy.ComputeSignatureWithChecker(c, file, sigWriter)
		}
		c.ClearExpressionTypeCache()
		c.PruneFileTransientCaches()
	}

	if waveFiles > 0 {
		numWorkers := len(proxyProgram.PartitionFilesForCheckers(files))
		if numWorkers < 1 {
			numWorkers = 1
		}
		order := make([]int, len(files))
		for i := range files {
			order[i] = i
		}
		if evictor != nil {
			evictor.sortIndices(order)
		}
		globalWave := waveFiles * numWorkers
		if evictor != nil && globalWave > 300 {
			globalWave = 300
		}
		runWorker := func(indices []int) {
			var sigWriter printer.EmitTextWriter
			if inc != nil && inc.proxy != nil {
				sigWriter = printer.NewTextWriter(newLine, 0)
			}
			var c *checker.Checker
			var services *transform.TransformServices
			var servicesInit bool
			var servicesPanic string
			var multiTransformState *transform.MultiTransformState
			waveCount := 0

			for _, i := range indices {
				if c == nil || waveCount >= waveFiles || (waveTypes > 0 && c.TypeCount >= waveTypes) {
					if c != nil {
						c.DisableExpressionTypeCache()
					}
					c = nil
					services = nil
					servicesInit = false
					servicesPanic = ""
					multiTransformState = nil
					c = proxyProgram.NewStandaloneChecker()
					multiTransformState = transform.NewMultiTransformState()
					waveCount = 0
				}
				processOne(c, &services, &servicesInit, &servicesPanic, multiTransformState, sigWriter, i)
				waveCount++
			}
			if c != nil {
				c.DisableExpressionTypeCache()
			}
		}
		for start := 0; start < len(order); {
			step := globalWave
			// Keep the first wave compact so the largest leaf files evict before subsequent waves allocate larger checkers.
			if start == 0 && evictor != nil && len(order) >= 300 && step > 100 {
				step = 100
			}
			end := min(start+step, len(order))
			wave := order[start:end]
			start = end

			if numWorkers == 1 || len(wave) <= 1 {
				runWorker(wave)
			} else {
				// Greedy LPT bin packing by file size so workers finish each wave barrier together.
				sorted := slices.Clone(wave)
				slices.SortFunc(sorted, func(a, b int) int {
					return len(files[b].Text()) - len(files[a].Text())
				})
				sub := make([][]int, numWorkers)
				loads := make([]int, numWorkers)
				for _, idx := range sorted {
					best := 0
					for w := 1; w < numWorkers; w++ {
						if loads[w] < loads[best] {
							best = w
						}
					}
					sub[best] = append(sub[best], idx)
					loads[best] += len(files[idx].Text()) + 256
				}
				var wg sync.WaitGroup
				for _, indices := range sub {
					if len(indices) == 0 {
						continue
					}
					wg.Go(func() { runWorker(indices) })
				}
				wg.Wait()
			}
			if evictor != nil {
				evictor.evictWave(wave, results)
			}
		}
		return
	}

	type group struct {
		checker *checker.Checker
		indices []int
	}
	var groups []*group
	byChecker := map[*checker.Checker]*group{}
	for i, file := range files {
		c, done := proxyProgram.GetTypeCheckerForFile(ctx, file)
		done()
		g := byChecker[c]
		if g == nil {
			g = &group{checker: c}
			byChecker[c] = g
			groups = append(groups, g)
		}
		g.indices = append(g.indices, i)
	}

	var wg sync.WaitGroup
	for _, g := range groups {
		wg.Go(func() {
			c, done := proxyProgram.GetTypeCheckerForFileExclusive(ctx, files[g.indices[0]])
			defer done()
			defer c.DisableExpressionTypeCache()

			var services *transform.TransformServices
			var servicesPanic string
			servicesInit := false
			multiTransformState := transform.NewMultiTransformState()
			var sigWriter printer.EmitTextWriter
			if inc != nil && inc.proxy != nil {
				sigWriter = printer.NewTextWriter(newLine, 0)
			}

			for _, i := range g.indices {
				processOne(c, &services, &servicesInit, &servicesPanic, multiTransformState, sigWriter, i)
			}
		})
	}
	wg.Wait()
}

func panicMessage(value any) string {
	return fmt.Sprintf("%v\n%s", value, debug.Stack())
}

func panicValueMessage(r any) string {
	switch e := r.(type) {
	case *diagnostics.ProjectError:
		return e.Message
	}
	return panicMessage(r)
}

func hasErrors(ds []*ast.Diagnostic) bool {
	for _, d := range ds {
		if d.Category() == tsdiagnostics.CategoryError {
			return true
		}
	}
	return false
}

// compileFiles 'transpiles' TypeScript project into a logically identical Luau project.
//
// writes rendered Luau source to the out directory.
func compileFiles(ctx context.Context, fs vfs.FS, program *compiler.Program, data *transform.ProjectData, pathTranslator *rojo.PathTranslator, sourceFiles []*ast.SourceFile, keepGoing bool, inc *incrementalBuild) *EmitResult {
	result := compileFilesPrinting(ctx, fs, program, data, pathTranslator, sourceFiles, keepGoing, data.ProjectOptions.WriteTransformedFiles, inc)
	if result.needsPrintedPositions {
		// If the first attempt dropped ASTs from program, reload cleanly before retrying with printUnchanged=true.
		reloaded := compiler.NewProgram(compiler.ProgramOptions{
			Config:               program.CommandLine(),
			Host:                 program.Host(),
			CheckSourceFilesOnly: program.CheckSourceFilesOnly(),
		})
		retryFiles := make([]*ast.SourceFile, 0, len(sourceFiles))
		for _, sf := range sourceFiles {
			if rf := reloaded.GetSourceFile(sf.FileName()); rf != nil {
				retryFiles = append(retryFiles, rf)
			}
		}
		// a clean compile that saves no state: the next build diffs from the last good one
		result = compileFilesPrinting(ctx, fs, reloaded, data, pathTranslator, retryFiles, keepGoing, true, nil)
	}
	return result
}

// compileFilesPrinting compiles the files. rbxtsc reports a diagnostic the compile finds at its position
// in the printed text of the file, so a diagnostic in a file that wasn't printed (printUnchanged is off
// and no plugin changed it) can't be reported as is: the result then only has needsPrintedPositions, and
// nothing was written. Builds without such a diagnostic, nearly all of them, don't pay for the prints.
func compileFilesPrinting(ctx context.Context, fs vfs.FS, program *compiler.Program, data *transform.ProjectData, pathTranslator *rojo.PathTranslator, sourceFiles []*ast.SourceFile, keepGoing bool, printUnchanged bool, inc *incrementalBuild) (emitResult *EmitResult) {
	compilerOptions := program.Options()

	outDir := compilerOptions.OutDir

	if inc != nil && !transform.DiagnosticService.HasErrors() && inc.upToDate(program, sourceFiles) {
		LogService.WriteLineIfVerbose("incremental: nothing changed")
		inc.session.lastCompiled = 0
		inc.refreshUpToDate()
		for _, warning := range inc.old.rojoWarnings {
			LogService.Warn(warning)
		}
		_, errs := PluginsForProgram(program)
		reportPluginErrors(errs)
		return &EmitResult{Diagnostics: transform.DiagnosticService.Flush(), rojoConfigFiles: inc.old.rojoConfigFiles}
	}

	rojoStart := time.Now()
	// The resolvers walk their directories and ask for the real path of every entry several times
	// (Realpath opens the file on Windows). Cache those answers while the resolvers are built; the cache
	// is dropped before the transform, so later queries and watch rebuilds see the file system as it is.
	rojoFS := cachedvfs.From(fs)
	var rojoResolver *rojo.RojoResolver
	if data.RojoConfigPath != "" {
		rojoResolver = rojo.FromPath(rojoFS, data.RojoConfigPath)
	} else {
		rojoResolver = rojo.Synthetic(rojoFS, outDir)
	}
	defer func() { emitResult.rojoConfigFiles = rojoResolver.ConfigFiles() }()

	for _, warning := range rojoResolver.GetWarnings() {
		LogService.Warn(warning)
	}

	var inputFileNames []string
	for _, sourceFile := range program.GetSourceFiles() {
		if !sourceFile.IsDeclarationFile && !program.IsSourceFileFromExternalLibrary(sourceFile) {
			inputFileNames = append(inputFileNames, sourceFile.FileName())
		}
	}
	benchmarkIfVerbose("check rojo config and file names", func() {
		checkRojoConfig(data, rojoResolver, getRootDirs(compilerOptions), inputFileNames, pathTranslator)

		for _, sourceFile := range program.GetSourceFiles() {
			if !strings.HasPrefix(nodepath.Normalize(sourceFile.FileName()), data.NodeModulesPath) {
				checkFileName(sourceFile.FileName())
			}
		}
	})

	projectType := data.ProjectOptions.Type
	if projectType == "" {
		projectType = inferProjectType(data, rojoResolver)
	}

	var pkgRojoResolvers []*rojo.RojoResolver
	if projectType == transform.ProjectTypePackage {
		for _, typeRoot := range compilerOptions.TypeRoots {
			pkgRojoResolvers = append(pkgRojoResolvers, rojo.Synthetic(rojoFS, typeRoot))
		}
	}
	nodeModulesPathMapping := createNodeModulesPathMapping(rojoFS, compilerOptions.TypeRoots)
	rojoFS.DisableAndClearCache()
	if inc != nil {
		inc.checkRojo(rojoResolver, pkgRojoResolvers, nodeModulesPathMapping)
	}
	if LogService.Verbose {
		LogService.Write("load rojo configs and package paths")
		benchmarkEnd(rojoStart)
	}

	if projectType != transform.ProjectTypePackage && data.RojoConfigPath == "" {
		return emitResultFailure("Non-package projects must have a Rojo project file!")
	}

	var runtimeLibRbxPath rojo.RbxPath
	if projectType != transform.ProjectTypePackage {
		runtimeLibRbxPath = rojoResolver.GetRbxPathFromFilePath(nodepath.Join(data.ProjectOptions.IncludePath, "RuntimeLib.lua"))
		if runtimeLibRbxPath == nil {
			return emitResultFailure("Rojo project contained no data for include folder!")
		} else if rojoResolver.GetNetworkType(runtimeLibRbxPath) != rojo.NetworkTypeUnknown {
			return emitResultFailure("Runtime library cannot be in a server-only or client-only container!")
		} else if rojoResolver.IsIsolated(runtimeLibRbxPath) {
			return emitResultFailure("Runtime library cannot be in an isolated container!")
		}
	}

	if transform.DiagnosticService.HasErrors() {
		return &EmitResult{EmitSkipped: true, Diagnostics: transform.DiagnosticService.Flush()}
	}

	LogService.WriteLineIfVerbose("compiling as " + string(projectType) + "..")

	proxyProgram := program
	var transformed map[string]string
	if len(PluginEntries(program)) > 0 {
		plugins, errs := PluginsForProgram(program)
		reportPluginErrors(errs)
		data.TransformersRan = len(plugins) > 0
		if len(plugins) > 0 {
			pluginOptions := PluginOptions{
				CurrentDirectory: data.ProjectPath,
				ProjectType:      string(data.ProjectOptions.Type),
				Verbose:          data.ProjectOptions.Verbose,
				Files:            sourceFiles,
				PrintUnchanged:   printUnchanged,
				StripComments:    data.ProjectOptions.StripComments,
			}
			if inc != nil {
				benchmarkIfVerbose("find the files for the transformers", func() {
					pluginOptions.Files, pluginOptions.Reused = inc.pluginWork(ctx, program, sourceFiles)
				})
				pluginOptions.ParseTransformed = inc.parseTransformed
				LogService.WriteLineIfVerbose(fmt.Sprintf("incremental: transformers run on %d/%d files", len(pluginOptions.Files), len(sourceFiles)))
			}
			var pluginDiagnostics []*ast.Diagnostic
			benchmarkIfVerbose("running transformers..", func() {
				transformed, pluginDiagnostics = RunPluginsCollect(ctx, program, plugins, pluginOptions)
			})
			plugins = nil
			if len(transformed) > 0 {
				LogService.WriteLineIfVerbose(fmt.Sprintf("%d/%d files re-printed", len(transformed), len(sourceFiles)))
			}
			if inc != nil && len(pluginDiagnostics) > 0 {
				// a plugin can report on another file than the one it was given, so only a full run reproduces them
				inc.blocked = true
			}
			transform.DiagnosticService.AddDiagnostics(pluginDiagnostics)
			if data.ProjectOptions.WriteTransformedFiles {
				for fileName, source := range transformed {
					if err := outputFile(pathTranslator.GetOutputTransformedPath(fileName), []byte(source)); err != nil {
						return emitResultFailure(err.Error())
					}
				}
			}
			if len(transformed) > 0 {
				if inc != nil {
					// Compute original program's d.ts signatures for reprinted files and their dependents
					// BEFORE releasing program's checkers and BEFORE parsing proxyProgram's ASTs.
					inc.computeOriginalSignatures(ctx, transformed)
				}
				program.ReleaseCheckers()
				if len(sourceFiles) >= 50 {
					runtime.GC()
				}
				proxyProgram = BuildProxyProgram(program, transformed, pluginOptions.ParseTransformed)
				if inc != nil && inc.session.Memory {
					inc.pruneProxyFiles(proxyProgram)
				}
			}
		}
	}

	if transform.DiagnosticService.HasErrors() {
		return &EmitResult{EmitSkipped: true, Diagnostics: transform.DiagnosticService.Flush()}
	}
	diags := transform.DiagnosticService.Flush()

	// pre-emit diagnostics of the files to compile, in parallel
	proxyFiles := make([]*ast.SourceFile, len(sourceFiles))
	for i, sourceFile := range sourceFiles {
		proxyFiles[i] = proxyProgram.GetSourceFile(sourceFile.FileName())
		if proxyFiles[i] == nil {
			panic("compileFiles: " + sourceFile.FileName() + " is not in the program")
		}
	}
	configDiagnostics := GetConfigDiagnostics(ctx, proxyProgram)
	allSourceFiles := sourceFiles
	if inc != nil {
		benchmarkIfVerbose("find the files to compile", func() {
			sourceFiles, proxyFiles = inc.filesToProcess(ctx, proxyProgram, sourceFiles, proxyFiles, configDiagnostics)
			if inc.original != nil && inc.proxy != nil && proxyProgram != program {
				inc.proxy.CopyIdenticalSignatures(inc.original)
			}
		})
		LogService.WriteLineIfVerbose(fmt.Sprintf("incremental: compiling %d/%d files", len(proxyFiles), len(allSourceFiles)))
		inc.session.lastCompiled = len(proxyFiles)
	}
	// On large non-declaration one-shot builds, drop replaced original ASTs and enable reverse-topological
	// AST eviction of finished proxy files so peak live heap stays bounded during checkAndTransformFiles.
	droppedOriginal := false
	var evictor *astEvictor
	canEvict := !compilerOptions.GetEmitDeclarations() && len(proxyFiles) >= 150 && (inc == nil || !inc.session.Memory) && os.Getenv("GOBLOX_EVICT_ASTS") != "0"
	if canEvict {
		if inc != nil {
			inc.prepareBeforeEvict(program, proxyProgram, allSourceFiles, true)
			inc.original.ClearFileListCache()
		}
		if proxyProgram != program && program.DropReplacedSourceFiles(proxyProgram) > 0 {
			droppedOriginal = true
			for i, sf := range allSourceFiles {
				allSourceFiles[i] = program.GetSourceFileByPath(sf.Path())
			}
			for i, sf := range sourceFiles {
				sourceFiles[i] = program.GetSourceFileByPath(sf.Path())
			}
		}
		evictor = newAstEvictor(proxyProgram, proxyFiles, func(sf *ast.SourceFile) bool {
			return inc == nil || inc.proxy == nil || !inc.proxy.NeedsSignature(sf)
		})
	} else if proxyProgram != program && !compilerOptions.GetEmitDeclarations() && len(proxyFiles) >= 150 && (inc == nil || !inc.session.Memory) {
		if inc != nil {
			inc.prepareBeforeEvict(program, proxyProgram, allSourceFiles, false)
			inc.original.ClearFileListCache()
		}
		if program.DropReplacedSourceFiles(proxyProgram) > 0 {
			droppedOriginal = true
			for i, sf := range allSourceFiles {
				allSourceFiles[i] = program.GetSourceFileByPath(sf.Path())
			}
			for i, sf := range sourceFiles {
				sourceFiles[i] = program.GetSourceFileByPath(sf.Path())
			}
		}
	}
	if droppedOriginal && len(allSourceFiles) >= 50 {
		runtime.GC()
	}
	var reloadedOrigProgram *compiler.Program
	ensureOrigProgram := func() (*compiler.Program, []*ast.SourceFile) {
		if !droppedOriginal && (evictor == nil || !evictor.evictedAny) {
			return program, sourceFiles
		}
		if reloadedOrigProgram == nil {
			reloadedOrigProgram = compiler.NewProgram(compiler.ProgramOptions{
				Config:               program.CommandLine(),
				Host:                 program.Host(),
				CheckSourceFilesOnly: program.CheckSourceFilesOnly(),
			})
		}
		reloadedFiles := make([]*ast.SourceFile, len(sourceFiles))
		for i, sf := range sourceFiles {
			reloadedFiles[i] = reloadedOrigProgram.GetSourceFile(sf.FileName())
		}
		return reloadedOrigProgram, reloadedFiles
	}
	// see compileFilesPrinting
	needsPrintedPositions := false
	checkPositions := func(diagnostics []*ast.Diagnostic) {
		if data.TransformersRan && !printUnchanged && inFileNotPrinted(diagnostics, transformed) {
			needsPrintedPositions = true
		}
	}
	results := make([]*fileResult, len(sourceFiles))
	var checkTime, transformTime, renderTime atomic.Int64
	phaseStart := time.Now()
	globalDiagnostics := proxyProgram.GetGlobalDiagnostics(ctx)
	if len(proxyFiles) > 0 {
		if waveFiles, _ := checkerWaveLimits(len(proxyFiles)); waveFiles > 0 {
			// Wave mode uses standalone checkers; release the pool checker GetGlobalDiagnostics initialized.
			proxyProgram.ReleaseCheckers()
		}
		benchmarkIfVerbose(fmt.Sprintf("check, transform and render %d files", len(proxyFiles)), func() {
			checkAndTransformFiles(ctx, proxyProgram, data, configDiagnostics, globalDiagnostics, inc, evictor, &checkTime, &transformTime, &renderTime, func(c *checker.Checker, services *transform.TransformServices, mts *transform.MultiTransformState, file *ast.SourceFile) *transform.TransformState {
				return transform.NewTransformState(
					proxyProgram,
					data,
					services,
					pathTranslator,
					mts,
					compilerOptions,
					rojoResolver,
					pkgRojoResolvers,
					nodeModulesPathMapping,
					runtimeLibRbxPath,
					c,
					projectType,
					file,
				)
			}, proxyFiles, results)
		})
		if LogService.Verbose {
			LogService.WriteLine(fmt.Sprintf("  of which check: %d ms, transform: %d ms, luau render: %d ms (summed over checkers; wall: %d ms)",
				time.Duration(checkTime.Load()).Milliseconds(),
				time.Duration(transformTime.Load()).Milliseconds(),
				time.Duration(renderTime.Load()).Milliseconds(),
				time.Since(phaseStart).Milliseconds()))
		}
		for i := range proxyFiles {
			result := results[i]
			proxyDiagnostics := result.proxyDiagnostics
			original := false
			if data.TransformersRan && hasErrors(proxyDiagnostics) {
				// The transformed source file has diagnostics, but we want to present the original diagnostic spans.
				// If the original file doesn't have diagnostics, the diagnostics are caused by a transformer and we display them instead.
				origProg, origFiles := ensureOrigProgram()
				sourceDiagnostics := GetPreEmitDiagnostics(ctx, origProg, origFiles[i])
				if hasErrors(sourceDiagnostics) {
					proxyDiagnostics = sourceDiagnostics
					original = true
					result.preEmitDiagnostics = append(slices.Clip(proxyDiagnostics), result.customDiagnostics...)
				}
			}
			if !original {
				checkPositions(proxyDiagnostics)
			}
			checkPositions(result.customDiagnostics)
		}
	} else {
		diags = append(diags, FilterCompatDiagnostics(globalDiagnostics)...)
	}

	// replay in file order: once a file has an error, roblox-ts transforms no further files
	type fileWrite struct {
		sourceFile *ast.SourceFile
		source     string
	}
	var fileWriteQueue []fileWrite
	var panics map[string]string
	failed := hasErrors(diags)
	// the order only decides which errors are reported, so a clean build doesn't pay for it
	replayOrder := make([]int, 0, len(proxyFiles))
	for i, result := range results {
		replayOrder = append(replayOrder, i)
		if hasErrors(result.preEmitDiagnostics) || hasErrors(result.transformDiagnostics) || result.panic != "" {
			replayOrder = nil
			break
		}
	}
	if replayOrder == nil {
		origProg, origFiles := ensureOrigProgram()
		replayOrder = fileReplayOrder(ctx, origProg, origFiles)
	}
	for _, i := range replayOrder {
		sourceFile := proxyFiles[i]
		result := results[i]
		diags = append(diags, result.preEmitDiagnostics...)
		if (failed && !keepGoing) || hasErrors(result.preEmitDiagnostics) {
			failed = true
			continue
		}
		if result.panic != "" {
			if panics == nil {
				panics = map[string]string{}
			}
			panics[sourceFile.FileName()] = result.panic
			message := result.panic
			if index := strings.IndexByte(message, '\n'); index >= 0 {
				message = message[:index]
			}
			diags = append(diags, diagnostics.CreateTextDiagnostic(
				"goblox could not compile "+sourceFile.FileName()+": "+message, tsdiagnostics.CategoryError,
			))
			failed = true
			continue
		}
		checkPositions(result.transformDiagnostics)
		diags = append(diags, result.transformDiagnostics...)
		if hasErrors(result.transformDiagnostics) {
			failed = true
			continue
		}
		fileWriteQueue = append(fileWriteQueue, fileWrite{sourceFile, result.source})
	}
	// diagnostics without a file, or reported for another file
	lateDiagnostics := transform.DiagnosticService.Flush()
	checkPositions(lateDiagnostics)
	if inc != nil && len(lateDiagnostics) > 0 {
		inc.blocked = true
	}
	diags = append(diags, lateDiagnostics...)

	if needsPrintedPositions {
		return &EmitResult{needsPrintedPositions: true}
	}

	if hasErrors(diags) && !keepGoing {
		return &EmitResult{EmitSkipped: true, Diagnostics: diags, Panics: panics}
	}

	// declaration errors must not leave Luau and declaration outputs from different builds
	var declarationWrites []declarationWrite
	if compilerOptions.GetEmitDeclarations() && len(fileWriteQueue) > 0 {
		declarationFiles := make([]*ast.SourceFile, len(fileWriteQueue))
		for i, write := range fileWriteQueue {
			declarationFiles[i] = write.sourceFile
		}
		var declarationDiagnostics []*ast.Diagnostic
		benchmarkIfVerbose("emit declaration files", func() {
			declarationWrites, declarationDiagnostics = emitDeclarations(ctx, program, proxyProgram, declarationFiles)
		})
		diags = append(diags, declarationDiagnostics...)
		if hasErrors(diags) && !keepGoing {
			return &EmitResult{EmitSkipped: true, Diagnostics: diags, Panics: panics}
		}
	}

	var emittedFiles []string
	var writeErr error
	benchmarkIfVerbose("writing compiled files", func() {
		type pendingWrite struct {
			path string
			text string
		}
		pending := make([]pendingWrite, 0, len(fileWriteQueue)+len(declarationWrites))
		dirs := map[string]bool{}
		for _, write := range fileWriteQueue {
			outPath := pathTranslator.GetOutputPath(write.sourceFile.FileName())
			if inc != nil && inc.unchangedOutput(write.sourceFile.FileName(), write.source) {
				continue
			}
			pending = append(pending, pendingWrite{path: outPath, text: write.source})
			dirs[nodepath.Dirname(outPath)] = true
		}
		var declarationSources map[string]string
		if inc != nil && inc.old != nil {
			declarationSources = make(map[string]string, len(fileWriteQueue))
			for _, write := range fileWriteQueue {
				declarationPath := declarationOutputPath(proxyProgram, write.sourceFile.FileName())
				declarationSources[declarationPath] = write.sourceFile.FileName()
				declarationSources[declarationPath+".map"] = write.sourceFile.FileName()
			}
		}
		for _, write := range declarationWrites {
			if sourceFileName, ok := declarationSources[write.fileName]; ok && inc.unchangedDeclaration(sourceFileName, write.fileName, write.text) {
				continue
			}
			pending = append(pending, pendingWrite{path: write.fileName, text: write.text})
			dirs[nodepath.Dirname(write.fileName)] = true
		}
		for dir := range dirs {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				writeErr = err
				return
			}
		}
		emitted := make([]string, len(pending))
		errs := make([]error, len(pending))
		writeOnlyChanged := data.ProjectOptions.WriteOnlyChanged
		wg := core.NewWorkGroup(proxyProgram.SingleThreaded())
		for i, w := range pending {
			wg.Queue(func() {
				if writeOnlyChanged {
					if existing, err := os.ReadFile(w.path); err == nil && string(existing) == w.text {
						return
					}
				}
				if err := outputFileInExistingDir(w.path, []byte(w.text)); err != nil {
					errs[i] = err
					return
				}
				emitted[i] = w.path
			})
		}
		wg.RunAndWait()
		for i, err := range errs {
			if err != nil {
				writeErr = err
				return
			}
			if emitted[i] != "" {
				emittedFiles = append(emittedFiles, emitted[i])
			}
		}
	})
	if writeErr != nil {
		return emitResultFailure(writeErr.Error())
	}

	if inc != nil && !hasErrors(diags) {
		benchmarkIfVerbose("save the incremental state", func() {
			inc.commit(ctx, program, proxyProgram, allSourceFiles, transformed, proxyFiles, results, declarationWrites, len(globalDiagnostics) > 0)
		})
	}

	return &EmitResult{EmittedFiles: emittedFiles, EmitSkipped: hasErrors(diags), Diagnostics: diags, Panics: panics}
}

// inFileNotPrinted is whether a diagnostic has a position in a file that isn't in printed.
func inFileNotPrinted(diagnostics []*ast.Diagnostic, printed map[string]string) bool {
	for _, d := range diagnostics {
		if d.File() != nil {
			if _, ok := printed[d.File().FileName()]; !ok {
				return true
			}
		}
	}
	return false
}

// reportPluginErrors adds the diagnostics of PluginsForProgram's errors.
func reportPluginErrors(errs []error) {
	for _, err := range errs {
		if message, isError := pluginErrorMessage(err); message != "" {
			category := tsdiagnostics.CategoryWarning
			if isError {
				category = tsdiagnostics.CategoryError
			}
			transform.DiagnosticService.AddDiagnostic(diagnostics.CreateTextDiagnostic(message, category))
		}
	}
}

// TYPETORCH_TRANSFORMER is the npm package of the transformer whose Go port goblox links by default.
const TYPETORCH_TRANSFORMER = "@typetorch/transformer"

var (
	skippedPluginsMu sync.Mutex
	skippedPlugins   = map[string]bool{}
)

// pluginErrorMessage is the diagnostic for an error of PluginsForProgram. A JavaScript transformer
// without a Go port is skipped with a warning, once per process (watch mode rebuilds don't repeat it);
// "" means it was already reported. @typetorch/transformer missing is an error: its macros would
// compile to calls of functions that don't exist.
func pluginErrorMessage(err error) (message string, isError bool) {
	var unregistered *UnregisteredPluginError
	if !errors.As(err, &unregistered) {
		return err.Error(), true
	}
	if unregistered.Name == TYPETORCH_TRANSFORMER {
		return "This goblox binary was built without the Go port of " + TYPETORCH_TRANSFORMER + " (build it with -tags typetorch, see docs/goblox/CLI.md)", true
	}
	skippedPluginsMu.Lock()
	defer skippedPluginsMu.Unlock()
	if skippedPlugins[unregistered.Name] {
		return "", false
	}
	skippedPlugins[unregistered.Name] = true
	return "goblox skips the tsconfig plugin \"" + unregistered.Name + "\": JavaScript transformers can't run, only " + TYPETORCH_TRANSFORMER + " (built in)", false
}
