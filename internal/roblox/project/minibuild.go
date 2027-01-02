package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/bundled"
	"github.com/microsoft/typescript-go/internal/checker"
	"github.com/microsoft/typescript-go/internal/compiler"
	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/execute/incremental"
	"github.com/microsoft/typescript-go/internal/json"
	"github.com/microsoft/typescript-go/internal/parser"
	"github.com/microsoft/typescript-go/internal/printer"
	"github.com/microsoft/typescript-go/internal/roblox/nodepath"
	"github.com/microsoft/typescript-go/internal/roblox/rojo"
	"github.com/microsoft/typescript-go/internal/roblox/transform"
	"github.com/microsoft/typescript-go/internal/tspath"
	"github.com/microsoft/typescript-go/internal/vfs"
	"github.com/microsoft/typescript-go/internal/vfs/cachedvfs"
)

// miniCompilerHost serves compact cached .d.ts stubs for clean, unchanged project dependencies
// while loading changed files and macro/decorator files from real sources.
type miniCompilerHost struct {
	compiler.CompilerHost
	blobDir      string
	dtsBlobDir   string
	changed      map[string]bool
	printed      map[string]string
	origProgram  *compiler.Program
	files        map[string]*incrementalFile
	symbols      map[string]*fileSymbolInfo
	useProxyDts  bool
	stubFailed   atomic.Bool
	proxyDiffers atomic.Bool
}

func (h *miniCompilerHost) GetSourceFile(opts ast.SourceFileParseOptions) *ast.SourceFile {
	if text, ok := h.printed[opts.FileName]; ok {
		return parser.ParseSourceFile(opts, text, core.EnsureScriptKindFromFileName(opts.FileName))
	}
	if h.changed[opts.FileName] {
		if h.origProgram != nil {
			if sf := h.origProgram.GetSourceFileByPath(opts.Path); sf != nil && sf.ParseOptions() == opts {
				return sf
			}
		}
		return h.CompilerHost.GetSourceFile(opts)
	}
	if entry, isProjectFile := h.files[opts.FileName]; isProjectFile {
		sym := h.symbols[opts.FileName]
		if !h.useProxyDts {
			if (entry != nil && entry.Reprinted) || (sym != nil && sym.OrigDtsHash != sym.ProxyDtsHash) {
				h.proxyDiffers.Store(true)
			}
		}
		if sym != nil && !sym.NeedsFullSource && h.dtsBlobDir != "" {
			if h.useProxyDts && sym.OrigDtsHash != "" && sym.OrigDtsHash == sym.ProxyDtsHash && h.origProgram != nil {
				if sf := h.origProgram.GetSourceFileByPath(opts.Path); sf != nil && sf.ParseOptions() == opts {
					return sf
				}
			}
			hash := sym.OrigDtsHash
			if h.useProxyDts {
				hash = sym.ProxyDtsHash
			}
			if hash != "" {
				if stub, ok := readDtsStub(h.dtsBlobDir, hash); ok {
					sf := parser.ParseSourceFile(opts, stub, core.ScriptKindTS)
					if len(sf.Diagnostics()) == 0 {
						return sf
					}
				}
			}
		}
		// Full source needed for this unchanged dependency
		if h.useProxyDts && entry != nil && entry.Reprinted {
			if entry.Printed != "" {
				return parser.ParseSourceFile(opts, entry.Printed, core.EnsureScriptKindFromFileName(opts.FileName))
			}
			if h.blobDir != "" && entry.PrintedHash != "" {
				blob := nodepath.Join(h.blobDir, entry.PrintedHash)
				contents, err := os.ReadFile(blob)
				text := string(contents)
				if err == nil && incremental.ComputeHash(text, false) == entry.PrintedHash {
					return parser.ParseSourceFile(opts, text, core.EnsureScriptKindFromFileName(opts.FileName))
				}
			}
			h.stubFailed.Store(true)
			return nil
		}
		if h.origProgram != nil {
			if sf := h.origProgram.GetSourceFileByPath(opts.Path); sf != nil && sf.ParseOptions() == opts {
				return sf
			}
		}
	}
	// Reuse already-parsed and bound library / node_modules SourceFiles (including @rbxts/types) from origMini.
	if h.origProgram != nil {
		if sf := h.origProgram.GetSourceFileByPath(opts.Path); sf != nil && sf.ParseOptions() == opts {
			return sf
		}
	}
	return h.CompilerHost.GetSourceFile(opts)
}

// printedBlobsValid checks that every unchanged reprinted file's printed-text blob is still present
// and intact in blobDir. Uses the racy-git-safe stat fast path on Linux and falls back to hashing
// recently-written or mismatched blobs so missing or corrupt blobs trigger a full rebuild.
func printedBlobsValid(blobDir string, files map[string]*incrementalFile, changedSet map[string]bool) bool {
	type check struct {
		hash string
		stat fileStatMeta
	}
	seen := make(map[string]bool, len(files))
	var checks []check
	for fileName, entry := range files {
		if changedSet[fileName] || entry == nil || entry.PrintedHash == "" || seen[entry.PrintedHash] {
			continue
		}
		seen[entry.PrintedHash] = true
		checks = append(checks, check{hash: entry.PrintedHash, stat: entry.PrintedStat})
	}
	if len(checks) == 0 {
		return true
	}
	nowNano := time.Now().UnixNano()
	var invalid atomic.Bool
	wg := core.NewWorkGroup(false)
	for _, c := range checks {
		wg.Queue(func() {
			if invalid.Load() {
				return
			}
			blob := nodepath.Join(blobDir, c.hash)
			if c.stat.matchesUnracy(blob, nowNano) {
				return
			}
			if h, ok := hashOSFile(blob); !ok || h != c.hash {
				invalid.Store(true)
			}
		})
	}
	wg.RunAndWait()
	return !invalid.Load()
}

// shapeChangeLeavesMiniBuild reports whether a changed file's new exports, as another changed file that imports it
// sees them, can reach a file the mini-build does not compile. A d.ts names the types it takes from other modules
// (import types, imported names, re-exports) instead of copying them, so a changed importer's export signature can
// stay the same while what its own importers see changes. Changes pass through changed importers; one that reaches
// an unchanged importer takes the full build, which rechecks the files that reference the files that reference a
// file whose shape changed, as tsc does.
func shapeChangeLeavesMiniBuild(changed []string, directImporters map[string][]string, changedImporters map[string][]string, oldExports func(string) *fileExportSig, newExports map[string]*fileExportSig, newImports map[string]map[string]*fileImportUsage) bool {
	reached := map[string]bool{}
	var queue []string
	for _, f := range changed {
		newSig, ok := newExports[f]
		if !ok {
			continue
		}
		for _, importer := range changedImporters[f] {
			if !reached[importer] && isDependentAffectedByExportDiff(oldExports(f), newSig, newImports[importer][f]) {
				reached[importer] = true
				queue = append(queue, importer)
			}
		}
	}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		if len(directImporters[f]) > 0 {
			return true
		}
		for _, importer := range changedImporters[f] {
			if !reached[importer] {
				reached[importer] = true
				queue = append(queue, importer)
			}
		}
	}
	return false
}

func computeRojoFingerprint(rojoResolver *rojo.RojoResolver, pkgRojoResolvers []*rojo.RojoResolver, nodeModulesPathMapping map[string]string) string {
	hash := sha256.New()
	rojoResolver.WriteFingerprint(hash)
	for _, resolver := range pkgRojoResolvers {
		resolver.WriteFingerprint(hash)
	}
	for _, key := range slices.Sorted(maps.Keys(nodeModulesPathMapping)) {
		fmt.Fprintf(hash, "%q=%q\n", key, nodeModulesPathMapping[key])
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// tryIncrementalMiniBuild compiles a small set of changed source files (e.g. a leaf edit or an
// additive/internal shared edit) in a minimal program containing only the changed files, project
// ambient files, and their transitive imports (served as compact cached .d.ts stubs when safe).
//
// If any precondition fails, any diagnostic/error occurs, or any other file's consumed exports are
// affected, it leaves disk untouched, flushes DiagnosticService, and returns ok=false so build()
// falls back seamlessly to the full program.
func tryIncrementalMiniBuild(
	ctx context.Context,
	fs vfs.FS,
	loaded *loadedConfig,
	data *transform.ProjectData,
	opts BuildOptions,
	pathTranslator *rojo.PathTranslator,
	outputs *projectOutputs,
	cachePath string,
	cacheBody []byte,
	pluginEntriesList []map[string]any,
	changed []string,
) (result *EmitResult, ok bool, err error) {
	compilerOptions := loaded.config.CompilerOptions()
	if compilerOptions.RootDir == "" {
		return nil, false, nil
	}

	var fullCache incrementalCache
	if json.Unmarshal(cacheBody, &fullCache) != nil || fullCache.UpToDate == nil || fullCache.Files == nil {
		return nil, false, nil
	}
	if len(fullCache.Symbols) == 0 {
		fullCache.Symbols = readIncrementalSymbols(cachePath, fullCache.Key)
	}
	if len(fullCache.Symbols) == 0 {
		return nil, false, nil
	}
	if len(fullCache.Proxy) == 0 {
		return nil, false, nil
	}
	if len(pluginEntriesList) > 0 && len(fullCache.Original) == 0 {
		return nil, false, nil
	}

	changedSet := make(map[string]bool, len(changed))
	for _, f := range changed {
		entry := fullCache.Files[f]
		sym := fullCache.Symbols[f]
		if entry == nil || !entry.Clean || sym == nil || sym.AffectsGlobal {
			return nil, false, nil
		}
		changedSet[f] = true
	}

	// Build Rojo resolvers and confirm the Rojo layout matches the cached build.
	walkFS := rojoWalkFS(fs)
	rojoFS := cachedvfs.From(walkFS)
	var rojoResolver *rojo.RojoResolver
	if data.RojoConfigPath != "" {
		rojoResolver = rojo.FromPath(rojoFS, data.RojoConfigPath)
	} else {
		rojoResolver = rojo.Synthetic(rojoFS, compilerOptions.OutDir)
	}
	// the walks below (type roots, node_modules) list only what they need
	walkFS.Close()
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

	if computeRojoFingerprint(rojoResolver, pkgRojoResolvers, nodeModulesPathMapping) != fullCache.RojoFingerprint {
		return nil, false, nil
	}
	if projectType != transform.ProjectTypePackage && data.RojoConfigPath == "" {
		return nil, false, nil
	}
	var runtimeLibRbxPath rojo.RbxPath
	if projectType != transform.ProjectTypePackage {
		runtimeLibRbxPath = rojoResolver.GetRbxPathFromFilePath(nodepath.Join(data.ProjectOptions.IncludePath, "RuntimeLib.lua"))
		if runtimeLibRbxPath == nil || rojoResolver.GetNetworkType(runtimeLibRbxPath) != rojo.NetworkTypeUnknown || rojoResolver.IsIsolated(runtimeLibRbxPath) {
			return nil, false, nil
		}
	}

	// Resolve plugins before creating the mini-program.
	var plugins []Plugin
	if len(pluginEntriesList) > 0 {
		var pluginErrs []error
		plugins, pluginErrs = pluginsForEntries(pluginEntriesList)
		if len(pluginErrs) > 0 {
			return nil, false, nil
		}
	}
	data.TransformersRan = len(plugins) > 0

	// Build root list: the changed files + any project ambient/global root files.
	miniRoots := make([]string, 0, len(changed)+4)
	miniRoots = append(miniRoots, changed...)
	for _, root := range fullCache.UpToDate.RootFiles {
		if changedSet[root] {
			continue
		}
		if tspath.IsDeclarationFileName(root) {
			miniRoots = append(miniRoots, root)
			continue
		}
		if sym := fullCache.Symbols[root]; sym != nil && sym.AffectsGlobal {
			miniRoots = append(miniRoots, root)
		}
	}

	// Single checker for small incremental edits avoids duplicating @rbxts/types in RAM.
	miniConfig := loaded.config.WithFileNamesAndCheckers(miniRoots, 1)
	blobDir := incrementalBlobDir(data, cachePath)
	dtsBlobDir := incrementalDtsBlobDir(blobDir)
	if len(plugins) > 0 && blobDir != "" && !printedBlobsValid(blobDir, fullCache.Files, changedSet) {
		return nil, false, nil
	}
	baseHost := compiler.NewCachedFSCompilerHost(loaded.host.cwd, loaded.host.fs, bundled.LibPath(), loaded.extendedConfigCache, nil, nil)
	origHost := &miniCompilerHost{
		CompilerHost: baseHost,
		blobDir:      blobDir,
		dtsBlobDir:   dtsBlobDir,
		changed:      changedSet,
		files:        fullCache.Files,
		symbols:      fullCache.Symbols,
		useProxyDts:  false,
	}
	origMini := compiler.NewProgram(compiler.ProgramOptions{
		Config:               miniConfig,
		Host:                 origHost,
		CheckSourceFilesOnly: true,
	})
	if origHost.stubFailed.Load() {
		return nil, false, nil
	}

	changedOrigFiles := make([]*ast.SourceFile, len(changed))
	newImports := make(map[string]map[string]*fileImportUsage, len(changed))
	for i, f := range changed {
		sf := origMini.GetSourceFile(f)
		if sf == nil || incremental.AffectsGlobalScope(sf) || fileNeedsFullSource(sf) != fullCache.Symbols[f].NeedsFullSource {
			return nil, false, nil
		}
		imp := extractImportUsage(origMini, sf)
		// If the file added or removed an imported module, fall back so referencedMap is rebuilt cleanly.
		if !sameImportTargets(imp, fullCache.Symbols[f].Imports) {
			return nil, false, nil
		}
		changedOrigFiles[i] = sf
		newImports[f] = imp
	}

	fallback := func() (*EmitResult, bool, error) {
		data.TransformersRan = false
		transform.DiagnosticService.Flush()
		return nil, false, nil
	}

	// Build reverse-importer index for just the changed files (O(total files), < 0.2 ms): the unchanged
	// importers, whose view of the changed file's exports must stay the same, and the changed ones, compiled here.
	directImporters := make(map[string][]string, len(changed))
	changedImporters := make(map[string][]string, len(changed))
	for otherFile, otherSym := range fullCache.Symbols {
		if otherSym == nil {
			continue
		}
		imports := otherSym.Imports
		if changedSet[otherFile] {
			imports = newImports[otherFile]
		}
		if len(imports) == 0 {
			continue
		}
		for _, f := range changed {
			if f == otherFile || imports[f] == nil {
				continue
			}
			if changedSet[otherFile] {
				changedImporters[f] = append(changedImporters[f], otherFile)
			} else {
				directImporters[f] = append(directImporters[f], otherFile)
			}
		}
	}
	// A changed file's signature, export signature and .d.ts stub are computed whenever any file imports it,
	// changed or not: the next build serves the stub to its importers and compares with the export signature.
	hasImporters := func(f string) bool {
		return len(directImporters[f]) > 0 || len(changedImporters[f]) > 0
	}

	newLine := compilerOptions.NewLine.GetNewLineCharacter()
	newOrigSigs := map[string]string{}
	newOrigExports := map[string]*fileExportSig{}
	newOrigDts := map[string]string{}
	newPrinted := map[string]string{}
	proxyMini := origMini

	if len(plugins) > 0 {
		pluginOpts := PluginOptions{
			CurrentDirectory: data.ProjectPath,
			ProjectType:      string(data.ProjectOptions.Type),
			Verbose:          data.ProjectOptions.Verbose,
			Files:            changedOrigFiles,
			StripComments:    data.ProjectOptions.StripComments,
		}
		pluginRes := RunPlugins(ctx, origMini, plugins, pluginOpts)
		if len(pluginRes.Diagnostics) > 0 {
			return fallback()
		}
		newPrinted = pluginRes.Transformed

		// Compute original .d.ts signatures for changed files that have dependents and check symbol diff.
		sigWriter := printer.NewTextWriter(newLine, 0)
		for _, sf := range changedOrigFiles {
			f := sf.FileName()
			if !hasImporters(f) {
				continue
			}
			c, done := origMini.GetTypeCheckerForFileExclusive(ctx, sf)
			c.EnableExpressionTypeCache()
			sig, dtsText, hasDiag := incremental.ComputeSingleDtsSignature(origMini, c, sf, sigWriter, decoratorText)
			c.DisableExpressionTypeCache()
			done()
			if sig == "" {
				return fallback()
			}
			expSig := computeExportSig(f, dtsText, hasDiag, decoratorText(sf))
			for _, impFile := range directImporters[f] {
				if isDependentAffectedByExportDiff(fullCache.Symbols[f].OrigExports, expSig, fullCache.Symbols[impFile].Imports[f]) {
					return fallback()
				}
			}
			newOrigSigs[f] = sig
			newOrigExports[f] = expSig
			if !hasDiag && dtsText != "" {
				newOrigDts[f] = dtsText
			}
		}
		if shapeChangeLeavesMiniBuild(changed, directImporters, changedImporters, func(f string) *fileExportSig { return fullCache.Symbols[f].OrigExports }, newOrigExports, newImports) {
			return fallback()
		}
		if len(newPrinted) > 0 || origHost.proxyDiffers.Load() {
			origMini.ReleaseCheckers()

			// Build proxyMini only with changed files (printed if modified) and proxy .d.ts stubs for clean deps.
			proxyHost := &miniCompilerHost{
				CompilerHost: baseHost,
				blobDir:      blobDir,
				dtsBlobDir:   dtsBlobDir,
				changed:      changedSet,
				printed:      newPrinted,
				origProgram:  origMini,
				files:        fullCache.Files,
				symbols:      fullCache.Symbols,
				useProxyDts:  true,
			}
			proxyMini = compiler.NewProgram(compiler.ProgramOptions{
				Config:               miniConfig,
				Host:                 proxyHost,
				CheckSourceFilesOnly: true,
			})
			if proxyHost.stubFailed.Load() {
				return fallback()
			}
		}
	}

	changedProxyFiles := make([]*ast.SourceFile, len(changed))
	for i, f := range changed {
		sf := proxyMini.GetSourceFile(f)
		if sf == nil {
			return fallback()
		}
		changedProxyFiles[i] = sf
	}

	configDiagnostics := GetConfigDiagnostics(ctx, proxyMini)
	if len(configDiagnostics) > 0 {
		return fallback()
	}
	globalDiagnostics := proxyMini.GetGlobalDiagnostics(ctx)
	if len(globalDiagnostics) > 0 {
		return fallback()
	}

	results := make([]*fileResult, len(changedProxyFiles))
	var checkTime, transformTime, renderTime atomic.Int64
	checkAndTransformFiles(ctx, proxyMini, data, configDiagnostics, globalDiagnostics, nil, nil, &checkTime, &transformTime, &renderTime, func(c *checker.Checker, services *transform.TransformServices, mts *transform.MultiTransformState, file *ast.SourceFile) *transform.TransformState {
		return transform.NewTransformState(
			proxyMini,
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
	}, changedProxyFiles, results)

	if transform.DiagnosticService.HasErrors() || len(transform.DiagnosticService.Flush()) > 0 {
		return fallback()
	}
	for _, res := range results {
		if res == nil || len(res.preEmitDiagnostics) > 0 || len(res.transformDiagnostics) > 0 || res.panic != "" {
			return fallback()
		}
	}

	// Compute proxy .d.ts signatures for changed files that have dependents and check symbol diff.
	newProxySigs := map[string]string{}
	newProxyExports := map[string]*fileExportSig{}
	newProxyDts := map[string]string{}
	sigWriter := printer.NewTextWriter(newLine, 0)
	for _, sf := range changedProxyFiles {
		f := sf.FileName()
		if !hasImporters(f) {
			continue
		}
		c, done := proxyMini.GetTypeCheckerForFileExclusive(ctx, sf)
		c.EnableExpressionTypeCache()
		sig, dtsText, hasDiag := incremental.ComputeSingleDtsSignature(proxyMini, c, sf, sigWriter, decoratorText)
		c.DisableExpressionTypeCache()
		done()
		if sig == "" {
			return fallback()
		}
		expSig := computeExportSig(f, dtsText, hasDiag, decoratorText(sf))
		for _, impFile := range directImporters[f] {
			if isDependentAffectedByExportDiff(fullCache.Symbols[f].ProxyExports, expSig, fullCache.Symbols[impFile].Imports[f]) {
				return fallback()
			}
		}
		newProxySigs[f] = sig
		newProxyExports[f] = expSig
		if !hasDiag && dtsText != "" {
			newProxyDts[f] = dtsText
		}
	}
	if shapeChangeLeavesMiniBuild(changed, directImporters, changedImporters, func(f string) *fileExportSig { return fullCache.Symbols[f].ProxyExports }, newProxyExports, newImports) {
		return fallback()
	}

	// Emit declarations for changed files if declaration emit is enabled.
	var declarationWrites []declarationWrite
	if compilerOptions.GetEmitDeclarations() {
		var declDiags []*ast.Diagnostic
		declarationWrites, declDiags = emitDeclarations(ctx, origMini, proxyMini, changedProxyFiles)
		if len(declDiags) > 0 {
			return fallback()
		}
	}

	// the plugins' warnings for the other files, which are as clean as their printed texts
	savedWarnings, found := savedWarningsWithoutProgram(fs, fullCache.Files, changedSet)
	if !found {
		return fallback()
	}
	transform.DiagnosticService.AddDiagnostics(savedWarnings)

	// Everything is clean and 0 other files are affected — commit outputs and patch cache!
	LogService.WriteLineIfVerbose(fmt.Sprintf("incremental: mini-build compiled %d/%d files", len(changedProxyFiles), len(fullCache.Files)))
	if err := copyInclude(data); err != nil {
		return nil, true, err
	}
	for _, warning := range rojoResolver.GetWarnings() {
		LogService.Warn(warning)
	}

	writeOnlyChanged := data.ProjectOptions.WriteOnlyChanged
	var emittedFiles []string
	declarationHashes := map[string]string{}
	declarationSources := map[string]string{}
	for i, sf := range changedProxyFiles {
		f := sf.FileName()
		if compilerOptions.GetEmitDeclarations() {
			declPath := declarationOutputPath(proxyMini, f)
			declarationSources[declPath] = f
			declarationSources[declPath+".map"] = f
		}
		outPath := pathTranslator.GetOutputPath(f)
		newHash := incremental.ComputeHash(results[i].source, false)
		oldEntry := fullCache.Files[f]
		if oldEntry == nil || oldEntry.OutputHash != newHash {
			if writeOnlyChanged {
				if existing, err := os.ReadFile(outPath); err == nil && string(existing) == results[i].source {
					continue
				}
			}
			if err := outputFile(outPath, []byte(results[i].source)); err != nil {
				return emitResultFailure(err.Error()), true, nil
			}
			emittedFiles = append(emittedFiles, outPath)
		}
	}
	for _, dw := range declarationWrites {
		newHash := incremental.ComputeHash(dw.text, false)
		declarationHashes[dw.fileName] = newHash
		if srcFile, ok := declarationSources[dw.fileName]; ok {
			if oldEntry := fullCache.Files[srcFile]; oldEntry != nil {
				oldHash := oldEntry.DtsHash
				if strings.HasSuffix(dw.fileName, ".map") {
					oldHash = oldEntry.DtsMapHash
				}
				if oldHash == newHash {
					continue
				}
			}
		}
		if writeOnlyChanged {
			if existing, err := os.ReadFile(dw.fileName); err == nil && string(existing) == dw.text {
				continue
			}
		}
		if err := outputFile(dw.fileName, []byte(dw.text)); err != nil {
			return emitResultFailure(err.Error()), true, nil
		}
		emittedFiles = append(emittedFiles, dw.fileName)
	}

	if err := syncProjectOutputs(fs, nil, outputs, true); err != nil {
		return nil, true, err
	}

	// Patch the cached state in-place for just the changed files.
	dtsBlobsToWrite := map[string]string{}
	printedBlobsToWrite := map[string]string{}
	origPatches := map[tspath.Path]incremental.FilePatch{}
	proxyPatches := map[tspath.Path]incremental.FilePatch{}
	useCaseSensitive := fs.UseCaseSensitiveFileNames()

	for i, sf := range changedOrigFiles {
		f := sf.FileName()
		origVersion := incremental.ComputeHash(sf.Text(), false)
		printedText, reprinted := newPrinted[f]
		proxyVersion := origVersion
		if reprinted {
			proxyVersion = incremental.ComputeHash(printedText, false)
		}

		entry := &incrementalFile{
			Reprinted:  reprinted,
			OutputHash: incremental.ComputeHash(results[i].source, false),
			Clean:      true,
		}
		entry.OutputStat, _ = readFileStatMeta(pathTranslator.GetOutputPath(f))
		if reprinted {
			entry.PrintedHash = proxyVersion
			if blobDir != "" {
				printedBlobsToWrite[proxyVersion] = printedText
			} else {
				entry.Printed = printedText
			}
		}
		if compilerOptions.GetEmitDeclarations() {
			declPath := declarationOutputPath(proxyMini, f)
			entry.DtsHash = declarationHashes[declPath]
			if entry.DtsHash != "" {
				entry.DtsStat, _ = readFileStatMeta(declPath)
			}
			entry.DtsMapHash = declarationHashes[declPath+".map"]
			if entry.DtsMapHash != "" {
				entry.DtsMapStat, _ = readFileStatMeta(declPath + ".map")
			}
		}
		fullCache.Files[f] = entry

		sym := *fullCache.Symbols[f]
		sym.Imports = newImports[f]
		sym.NeedsFullSource = fileNeedsFullSource(sf)
		sym.AffectsGlobal = false
		// What this build did not compute for the new text is dropped, never kept from the old text: a file
		// nothing imports has no export signature or stub until a build that gives it an importer (always a full
		// one) computes them, and a d.ts with a diagnostic has no stub, so its importers load the source.
		sym.OrigExports, sym.ProxyExports, sym.OrigDtsHash, sym.ProxyDtsHash = nil, nil, "", ""
		if exp, ok := newOrigExports[f]; ok {
			sym.OrigExports = exp
		}
		if exp, ok := newProxyExports[f]; ok {
			sym.ProxyExports = exp
		}
		if dts, ok := newOrigDts[f]; ok {
			h := incremental.ComputeHash(dts, false)
			sym.OrigDtsHash = h
			dtsBlobsToWrite[h] = dts
		}
		if dts, ok := newProxyDts[f]; ok {
			h := incremental.ComputeHash(dts, false)
			sym.ProxyDtsHash = h
			dtsBlobsToWrite[h] = dts
		}
		fullCache.Symbols[f] = &sym

		path := tspath.ToPath(f, loaded.host.cwd, useCaseSensitive)
		origPatches[path] = incremental.FilePatch{Version: origVersion, Signature: newOrigSigs[f]}
		proxyPatches[path] = incremental.FilePatch{Version: proxyVersion, Signature: newProxySigs[f]}
	}

	// Update UpToDate.Inputs hashes and stat metadata for changed files.
	for i := range fullCache.UpToDate.Inputs {
		in := &fullCache.UpToDate.Inputs[i]
		if !changedSet[in.FileName] {
			continue
		}
		if sf := origMini.GetSourceFile(in.FileName); sf != nil {
			in.Hash = incremental.ComputeHash(sf.Text(), false)
			in.Stat, _ = readFileStatMeta(in.FileName)
		}
	}

	// Write any newly created printed / .d.ts stub blobs, update PrintedStat, and run blob GC.
	if blobDir != "" {
		writeBlob := func(dir string, name string, text string) error {
			blob := nodepath.Join(dir, name)
			if _, statErr := os.Stat(blob); statErr == nil {
				return nil
			}
			tmp := fmt.Sprintf("%s.%d.tmp", blob, time.Now().UnixNano())
			if writeErr := outputFile(tmp, []byte(text)); writeErr != nil {
				return writeErr
			}
			if renameErr := os.Rename(tmp, blob); renameErr != nil {
				_ = os.Remove(tmp)
				return renameErr
			}
			return nil
		}
		for h, txt := range printedBlobsToWrite {
			if err := writeBlob(blobDir, h, txt); err != nil {
				LogService.WriteLineIfVerbose("incremental: mini-build blob write failed: " + err.Error())
				_ = os.Remove(cachePath)
				goto doneCache
			}
		}
		for _, sf := range changedOrigFiles {
			if entry := fullCache.Files[sf.FileName()]; entry != nil && entry.PrintedHash != "" {
				entry.PrintedStat, _ = readFileStatMeta(nodepath.Join(blobDir, entry.PrintedHash))
			}
		}
		if dtsBlobDir != "" {
			for h, txt := range dtsBlobsToWrite {
				if err := writeBlob(dtsBlobDir, dtsBlobKey(h), txt); err != nil {
					LogService.WriteLineIfVerbose("incremental: mini-build dts blob write failed: " + err.Error())
					_ = os.Remove(cachePath)
					goto doneCache
				}
			}
		}
		livePrinted := make(map[string]bool, len(fullCache.Files))
		for _, entry := range fullCache.Files {
			if entry != nil && entry.PrintedHash != "" {
				livePrinted[entry.PrintedHash] = true
			}
		}
		_ = gcBlobDir(blobDir, livePrinted, opts.Incremental)
		if dtsBlobDir != "" {
			liveDts := make(map[string]bool, len(fullCache.Symbols)*2)
			for _, sym := range fullCache.Symbols {
				if sym == nil {
					continue
				}
				if sym.OrigDtsHash != "" {
					liveDts[dtsBlobKey(sym.OrigDtsHash)] = true
				}
				if sym.ProxyDtsHash != "" {
					liveDts[dtsBlobKey(sym.ProxyDtsHash)] = true
				}
			}
			_ = gcBlobDir(dtsBlobDir, liveDts, opts.Incremental)
		}
	}

	{
		buildInfoPath := strings.TrimSuffix(cachePath, ".goblox"+nodepath.Extname(cachePath)) + nodepath.Extname(cachePath)
		var patchErr error
		if len(fullCache.Original) > 0 {
			fullCache.Original, patchErr = incremental.PatchBuildInfo(fullCache.Original, buildInfoPath, loaded.host.cwd, useCaseSensitive, origPatches)
		}
		if patchErr == nil {
			fullCache.Proxy, patchErr = incremental.PatchBuildInfo(fullCache.Proxy, buildInfoPath, loaded.host.cwd, useCaseSensitive, proxyPatches)
		}
		if patchErr != nil {
			LogService.WriteLineIfVerbose("incremental: mini-build patch failed: " + patchErr.Error())
			_ = os.Remove(cachePath)
			_ = os.Remove(incrementalSymbolsPath(cachePath))
		} else if symErr := writeIncrementalSymbols(cachePath, fullCache.Key, fullCache.Symbols); symErr != nil {
			_ = os.Remove(cachePath)
			_ = os.Remove(incrementalSymbolsPath(cachePath))
		} else {
			fullCache.Symbols = nil
			if body, marshalErr := json.Marshal(&fullCache, json.Deterministic(true)); marshalErr != nil {
				_ = os.Remove(cachePath)
				_ = os.Remove(incrementalSymbolsPath(cachePath))
			} else if writeErr := writeIncrementalCacheBody(cachePath, body); writeErr != nil {
				_ = os.Remove(cachePath)
				_ = os.Remove(incrementalSymbolsPath(cachePath))
			}
		}
	}

doneCache:
	opts.Incremental.lastCompiled = len(changedProxyFiles)
	opts.Incremental.lastWithoutProgram = false
	opts.Incremental.cachePath = cachePath
	return &EmitResult{EmittedFiles: emittedFiles, Diagnostics: transform.DiagnosticService.Flush()}, true, nil
}
