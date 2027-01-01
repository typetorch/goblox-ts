package project

// Incremental builds: which files a build has to process, and what it can reuse from the last good build.
//
// There are two states, because the plugins depend on types and the compiled text depends on the plugins:
//
//	original program -> affected files -> plugins run on those, the others reuse their printed text
//	proxy program    -> affected files -> check, transform and render those, the others keep their output
//
// A file stops being "clean" when its text changes or when the d.ts signature of something it depends on
// changes (internal/execute/incremental). A state is only replaced by a build that succeeded: a build with
// errors writes nothing and commits nothing, so the next build compares with the same last good state, finds
// the same files and reports the same errors, until they are fixed. Files with any diagnostic of the compile are not
// clean either, so their warnings are reported by every build. The plugins' warnings are saved with the file's printed
// text instead (pluginwarnings.go).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/compiler"
	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/execute/incremental"
	"github.com/microsoft/typescript-go/internal/json"
	"github.com/microsoft/typescript-go/internal/outputpaths"
	"github.com/microsoft/typescript-go/internal/parser"
	"github.com/microsoft/typescript-go/internal/roblox/nodepath"
	"github.com/microsoft/typescript-go/internal/roblox/rojo"
	"github.com/microsoft/typescript-go/internal/roblox/transform"
	"github.com/microsoft/typescript-go/internal/tspath"
	"github.com/microsoft/typescript-go/internal/vfs"
)

// IncrementalSession keeps the last good state between builds. Persist reads and writes the cache file next
// to tsBuildInfoFile, when the tsconfig has `incremental` or `composite`. Memory keeps the state for the next
// build of the session in any case (watch mode). With neither, builds are not incremental.
type IncrementalSession struct {
	Persist bool
	Memory  bool
	// Background finishes saving the state after the build returns (watch mode): the outputs are written
	// and reported first, and the next build waits for the save.
	Background bool

	// saving is the save that Background left running
	saving sync.WaitGroup

	state *incrementalState
	// cachePath is the cache file of the last build that had one
	cachePath string
	// proxyFiles keeps the parsed and bound text of re-printed files between the builds of a session
	proxyFiles sync.Map // tspath.Path -> *ast.SourceFile
	// lastCompiled counts the files the last build checked and transformed
	lastCompiled int
	// lastWithoutProgram is whether the last build was a no-change build without a program (tryUpToDate)
	lastWithoutProgram bool
	// blobs are the printed-text blobs known to be on disk, by path
	blobs   map[string]bool
	blobsMu sync.Mutex
}

// knownBlob is whether the blob at path is known to be on disk.
func (s *IncrementalSession) knownBlob(path string) bool {
	s.blobsMu.Lock()
	defer s.blobsMu.Unlock()
	return s.blobs[path]
}

// setKnownBlob records whether the blob at path is on disk.
func (s *IncrementalSession) setKnownBlob(path string, present bool) {
	s.blobsMu.Lock()
	defer s.blobsMu.Unlock()
	if !present {
		delete(s.blobs, path)
		return
	}
	if s.blobs == nil {
		s.blobs = map[string]bool{}
	}
	s.blobs[path] = true
}

type incrementalState struct {
	key string
	// original is nil when the project has no plugins: proxy is then the only program
	original *incremental.Program
	proxy    *incremental.Program
	// files has an entry for every compiled file, by file name
	files           map[string]*incrementalFile
	symbols         map[string]*fileSymbolInfo
	rojoFingerprint string
	rojoWarnings    []string
	// rojoConfigFiles are the Rojo project files of the build (watch mode only: not in the cache file)
	rojoConfigFiles []string
}

// incrementalFile is what the last good build knows about one compiled file.
type incrementalFile struct {
	// Printed is the plugins' output, when they changed the file (Reprinted). The cache file has only its hash,
	// PrintedHash: the text is in a blob of the build's blob directory, read when plugin work needs it (printed).
	// Without a blob directory the text is in the cache file.
	Printed     string       `json:"printed,omitzero"`
	PrintedHash string       `json:"printedHash,omitzero"`
	PrintedStat fileStatMeta `json:"printedStat,omitzero"`
	Reprinted   bool         `json:"reprinted,omitzero"`
	// printedLoaded is whether Printed has the text of PrintedHash
	printedLoaded bool
	OutputHash    string       `json:"outputHash"`
	OutputStat    fileStatMeta `json:"outputStat,omitzero"`
	// DtsHash and DtsMapHash are the hashes of its declaration outputs, when the build emits them
	DtsHash    string       `json:"dtsHash,omitzero"`
	DtsStat    fileStatMeta `json:"dtsStat,omitzero"`
	DtsMapHash string       `json:"dtsMapHash,omitzero"`
	DtsMapStat fileStatMeta `json:"dtsMapStat,omitzero"`
	// Clean is false when the file had diagnostics, which the next build has to report again
	Clean bool `json:"clean,omitzero"`
	// Warnings are what the plugins reported for the file when they last ran on it, reported again with its
	// printed text
	Warnings []savedWarning `json:"warnings,omitzero"`
}

// incrementalBuild is the work of one build.
type incrementalBuild struct {
	session *IncrementalSession
	key     string
	// cachePath is "" when the state stays in memory
	cachePath string
	// blobDir has the plugins' printed texts of the cache file, by hash ("" keeps them in the cache file)
	blobDir string
	// what begin was given, for the no-change build of the next process (upToDateState)
	program        *compiler.Program
	pathTranslator *rojo.PathTranslator
	outputs        *projectOutputs
	sourceFiles    []*ast.SourceFile
	old            *incrementalState
	// staleOutputs are the compiled files whose output is missing or is not what the last build wrote
	staleOutputs map[string]bool

	original *incremental.Program
	proxy    *incremental.Program
	// blocked is set by a diagnostic that belongs to no compiled file, which only a full build reproduces
	blocked bool
	// pluginRan are the files the plugins ran on, and pluginWarnings what they reported for them
	pluginRan       map[string]bool
	pluginWarnings  map[string][]savedWarning
	rojoFingerprint string
	rojoWarnings    []string
	rojoConfigFiles []string

	// symbol-level export signatures and .d.ts stubs collected during this build
	symMu             sync.Mutex
	newOrigExports    map[string]*fileExportSig
	newProxyExports   map[string]*fileExportSig
	newOrigDts        map[string]string
	newProxyDts       map[string]string
	dirtyOrigPaths    map[tspath.Path]bool
	precomputedInputs map[string]upToDateInput
	precomputedMeta   map[string]precomputedFileMeta
}

type precomputedFileMeta struct {
	imports         map[string]*fileImportUsage
	needsFullSource bool
	affectsGlobal   bool
}

// incrementalEligible is false for what the state can't describe. KeepGoing writes the good files of a
// failed build. writeTransformedFiles and logTruthyChanges are about every file. removeComments takes the JSDoc
// @metadata tags out of the d.ts signatures, though macros read them from other files.
// assumeChangesOnlyAffectDirectDependencies skips dependents on purpose. Declaration outputs are tracked like the
// Luau ones (DtsHash): a file's d.ts is emitted again whenever the file is compiled again, which is when its
// d.ts signature or one it depends on changed, as in tsc's incremental emit.
func incrementalEligible(opts BuildOptions, data *transform.ProjectData, options *core.CompilerOptions) bool {
	if opts.Incremental == nil || opts.KeepGoing {
		return false
	}
	if data.ProjectOptions.WriteTransformedFiles || data.ProjectOptions.LogTruthyChanges {
		return false
	}
	if options.RemoveComments.IsTrue() || options.AssumeChangesOnlyAffectDirectDependencies.IsTrue() {
		return false
	}
	// a persisted state follows the tsconfig, like tsc's .tsbuildinfo
	return opts.Incremental.Memory || opts.Incremental.Persist && options.IsIncremental()
}

// incrementalCachePath is the cache file next to the build info file: out/tsconfig.tsbuildinfo has
// out/tsconfig.goblox.tsbuildinfo.
func incrementalCachePath(buildInfoPath string) string {
	if buildInfoPath == "" {
		return ""
	}
	extension := nodepath.Extname(buildInfoPath)
	return strings.TrimSuffix(buildInfoPath, extension) + ".goblox" + extension
}

// incrementalSymbolsPath is the sibling file for symbol-level export/import metadata
// (out/tsconfig.goblox.symbols.tsbuildinfo), kept separate so no-change builds (tryUpToDate)
// skip reading and checksumming it.
func incrementalSymbolsPath(cachePath string) string {
	if cachePath == "" {
		return ""
	}
	extension := nodepath.Extname(cachePath)
	return strings.TrimSuffix(cachePath, extension) + ".symbols" + extension
}

// WaitForSave waits for the save a Background build left running.
func (s *IncrementalSession) WaitForSave() {
	s.saving.Wait()
}

// Forget drops the state, in memory and in the cache file, so that the next build compiles every file.
func (s *IncrementalSession) Forget() {
	s.saving.Wait()
	s.state = nil
	if s.cachePath != "" {
		_ = os.Remove(s.cachePath)
		_ = os.Remove(incrementalSymbolsPath(s.cachePath))
	}
}

// Hibernate drops the state kept in memory, but not the cache file: the next build reads the cache file, as
// a new process would, or compiles every file when there is none.
func (s *IncrementalSession) Hibernate() {
	s.saving.Wait()
	s.state = nil
	s.proxyFiles.Clear()
}

// begin picks the state to compare with and checks the outputs it describes.
func (s *IncrementalSession) begin(fs vfs.FS, loaded *loadedConfig, data *transform.ProjectData, pathTranslator *rojo.PathTranslator, program *compiler.Program, sourceFiles []*ast.SourceFile, outputs *projectOutputs) *incrementalBuild {
	s.saving.Wait()
	s.lastWithoutProgram = false
	b := &incrementalBuild{session: s}
	b.key = incrementalKey(fs, loaded, data, pathTranslator, PluginEntries(program), outputs)
	b.program, b.pathTranslator, b.outputs, b.sourceFiles = program, pathTranslator, outputs, sourceFiles
	if b.key == "" {
		return nil
	}
	if s.Persist && program.Options().IsIncremental() {
		b.cachePath = incrementalCachePath(pathTranslator.BuildInfoOutputPath)
		if b.cachePath == "" && !s.Memory {
			return nil
		}
		if b.cachePath != "" {
			s.cachePath = b.cachePath
			b.blobDir = incrementalBlobDir(data, b.cachePath)
		}
		if b.cachePath != "" && s.state == nil {
			s.state = readIncrementalCache(b.cachePath, b.key, loaded, program)
		}
	}
	if s.state != nil && s.state.key == b.key {
		b.old = s.state
		b.staleOutputs = staleOutputs(b.old, pathTranslator, program, sourceFiles)
	}
	return b
}

// staleOutputs hashes the outputs of every compiled file that has them in the state: its Luau and, when the
// build emits them, its declaration files.
func staleOutputs(state *incrementalState, pathTranslator *rojo.PathTranslator, program *compiler.Program, sourceFiles []*ast.SourceFile) map[string]bool {
	options := program.Options()
	declarationMaps := options.GetAreDeclarationMapsEnabled()
	nowNano := time.Now().UnixNano()
	isStale := func(path string, hash string, stat fileStatMeta) bool {
		if hash == "" {
			return true
		}
		if stat.matchesUnracy(path, nowNano) {
			return false
		}
		h, ok := hashOSFile(path)
		return !ok || h != hash
	}
	stale := make([]bool, len(sourceFiles))
	wg := core.NewWorkGroup(false)
	for i, sourceFile := range sourceFiles {
		entry := state.files[sourceFile.FileName()]
		if entry == nil {
			continue
		}
		wg.Queue(func() {
			stale[i] = isStale(pathTranslator.GetOutputPath(sourceFile.FileName()), entry.OutputHash, entry.OutputStat)
			if !stale[i] && pathTranslator.Declaration {
				declarationPath := declarationOutputPath(program, sourceFile.FileName())
				stale[i] = isStale(declarationPath, entry.DtsHash, entry.DtsStat) || declarationMaps && isStale(declarationPath+".map", entry.DtsMapHash, entry.DtsMapStat)
			}
		})
	}
	wg.RunAndWait()
	result := map[string]bool{}
	for i, isStale := range stale {
		if isStale {
			result[sourceFiles[i].FileName()] = true
		}
	}
	return result
}

// upToDate is the no-change build: every input and output is what the last good build saw, and it left no
// diagnostic to report again.
func (b *incrementalBuild) upToDate(program *compiler.Program, sourceFiles []*ast.SourceFile) bool {
	if b.old == nil || len(b.staleOutputs) > 0 {
		return false
	}
	for _, sourceFile := range sourceFiles {
		entry := b.old.files[sourceFile.FileName()]
		if entry == nil || !entry.Clean {
			return false
		}
	}
	base := b.old.original
	if base == nil {
		base = b.old.proxy
	}
	return base.SameFiles(program)
}

// checkRojo drops the old state when a project file changed what the resolvers answer.
func (b *incrementalBuild) checkRojo(rojoResolver *rojo.RojoResolver, pkgRojoResolvers []*rojo.RojoResolver, nodeModulesPathMapping map[string]string) {
	hash := sha256.New()
	rojoResolver.WriteFingerprint(hash)
	for _, resolver := range pkgRojoResolvers {
		resolver.WriteFingerprint(hash)
	}
	for _, key := range slices.Sorted(maps.Keys(nodeModulesPathMapping)) {
		fmt.Fprintf(hash, "%q=%q\n", key, nodeModulesPathMapping[key])
	}
	b.rojoFingerprint = hex.EncodeToString(hash.Sum(nil))
	b.rojoWarnings = rojoResolver.GetWarnings()
	b.rojoConfigFiles = rojoResolver.ConfigFiles()
	if b.old != nil && b.old.rojoFingerprint != b.rojoFingerprint {
		LogService.WriteLineIfVerbose("incremental: the Rojo project changed, compiling everything")
		b.old = nil
		b.staleOutputs = nil
	}
}

func (b *incrementalBuild) newProgram(ctx context.Context, program *compiler.Program, old *incremental.Program, isProxy bool) *incremental.Program {
	state := incremental.NewProgram(program, old, nil, nil, false)
	state.SetSignatureSalt(decoratorText)
	state.SetOnDtsEmit(func(file *ast.SourceFile, dtsText string, hasDiag bool) {
		sig := computeExportSig(file.FileName(), dtsText, hasDiag, decoratorText(file))
		b.symMu.Lock()
		if isProxy {
			if b.newProxyExports == nil {
				b.newProxyExports = map[string]*fileExportSig{}
				b.newProxyDts = map[string]string{}
			}
			b.newProxyExports[file.FileName()] = sig
			if !hasDiag && dtsText != "" {
				b.newProxyDts[file.FileName()] = dtsText
			}
		} else {
			if b.newOrigExports == nil {
				b.newOrigExports = map[string]*fileExportSig{}
				b.newOrigDts = map[string]string{}
			}
			b.newOrigExports[file.FileName()] = sig
			if !hasDiag && dtsText != "" {
				b.newOrigDts[file.FileName()] = dtsText
			}
		}
		b.symMu.Unlock()
	})
	if b.old != nil && len(b.old.symbols) > 0 {
		state.SetDependentFilter(func(changedPath tspath.Path, dependentPath tspath.Path) bool {
			changedFile := program.GetSourceFileByPath(changedPath)
			depFile := program.GetSourceFileByPath(dependentPath)
			if changedFile == nil || depFile == nil {
				return true
			}
			oldChanged := b.old.symbols[changedFile.FileName()]
			oldDep := b.old.symbols[depFile.FileName()]
			if oldChanged == nil || oldDep == nil {
				return true
			}
			var oldSig, newSig *fileExportSig
			b.symMu.Lock()
			if isProxy {
				oldSig = oldChanged.ProxyExports
				newSig = b.newProxyExports[changedFile.FileName()]
			} else {
				oldSig = oldChanged.OrigExports
				newSig = b.newOrigExports[changedFile.FileName()]
			}
			b.symMu.Unlock()
			return isDependentAffectedByExportDiff(oldSig, newSig, oldDep.Imports[changedFile.FileName()])
		})
	}
	state.CollectAffectedFiles(ctx)
	return state
}

// reset drops what an attempt of compileFilesPrinting computed, for another attempt from the same old state (which
// the attempts only read: its programs are detached).
func (b *incrementalBuild) reset() {
	b.original, b.proxy, b.blocked = nil, nil, false
	b.pluginRan, b.pluginWarnings = nil, nil
	b.newOrigExports, b.newProxyExports, b.newOrigDts, b.newProxyDts = nil, nil, nil, nil
	b.dirtyOrigPaths, b.precomputedInputs, b.precomputedMeta = nil, nil, nil
}

// pluginWork returns the files the plugins have to run on and the printed text of the others. printFiles are run on
// in any case (compileFiles prints them).
func (b *incrementalBuild) pluginWork(ctx context.Context, program *compiler.Program, sourceFiles []*ast.SourceFile, printFiles map[string]bool) ([]*ast.SourceFile, map[string]string) {
	var old *incremental.Program
	if b.old != nil {
		old = b.old.original
	}
	b.original = b.newProgram(ctx, program, old, false)
	printedTexts := b.loadPrintedTexts(sourceFiles)
	files := make([]*ast.SourceFile, 0, len(sourceFiles))
	reused := map[string]string{}
	for _, file := range sourceFiles {
		var entry *incrementalFile
		if b.old != nil {
			entry = b.old.files[file.FileName()]
		}
		if entry == nil || !b.original.IsClean(file) || printFiles[file.FileName()] {
			files = append(files, file)
		} else if entry.Reprinted {
			if printed, ok := printedTexts[file.FileName()]; ok {
				reused[file.FileName()] = printed
			} else {
				// the plugins' text is gone from the blob directory: print the file again
				files = append(files, file)
			}
		}
	}
	return files, reused
}

// loadPrintedTexts reads the printed texts of the reprinted entries of sourceFiles that the state has only the hash
// of, in parallel. A missing or corrupt blob leaves its file out of the result.
func (b *incrementalBuild) loadPrintedTexts(sourceFiles []*ast.SourceFile) map[string]string {
	texts := map[string]string{}
	if b.old == nil {
		return texts
	}
	var mu sync.Mutex
	wg := core.NewWorkGroup(false)
	for _, file := range sourceFiles {
		entry := b.old.files[file.FileName()]
		if entry == nil || !entry.Reprinted {
			continue
		}
		if entry.printedLoaded || entry.PrintedHash == "" {
			texts[file.FileName()] = entry.Printed
			continue
		}
		wg.Queue(func() {
			if b.blobDir == "" {
				return
			}
			blob := nodepath.Join(b.blobDir, entry.PrintedHash)
			contents, err := os.ReadFile(blob)
			text := string(contents)
			if err != nil || incremental.ComputeHash(text, false) != entry.PrintedHash {
				// this build writes it again
				if err == nil {
					_ = os.Remove(blob)
				}
				b.session.setKnownBlob(blob, false)
				return
			}
			b.session.setKnownBlob(blob, true)
			mu.Lock()
			texts[file.FileName()] = text
			mu.Unlock()
		})
	}
	wg.RunAndWait()
	return texts
}

// parseTransformed serves the plugins' text from the session when it did not change. Only a session with more
// builds to come (Memory) keeps the files.
func (b *incrementalBuild) parseTransformed(opts ast.SourceFileParseOptions, text string) *ast.SourceFile {
	if !b.session.Memory {
		return parser.ParseSourceFile(opts, text, core.EnsureScriptKindFromFileName(opts.FileName))
	}
	if value, ok := b.session.proxyFiles.Load(opts.Path); ok {
		if file := value.(*ast.SourceFile); file.Text() == text && file.ParseOptions() == opts {
			return file
		}
	}
	file := parser.ParseSourceFile(opts, text, core.EnsureScriptKindFromFileName(opts.FileName))
	b.session.proxyFiles.Store(opts.Path, file)
	return file
}

// pruneProxyFiles drops the session's re-printed files that proxyProgram doesn't use: deleted files, files the
// plugins no longer change and older texts.
func (b *incrementalBuild) pruneProxyFiles(proxyProgram *compiler.Program) {
	files := proxyProgram.FilesByPath()
	b.session.proxyFiles.Range(func(key, value any) bool {
		if files[key.(tspath.Path)] != value.(*ast.SourceFile) {
			b.session.proxyFiles.Delete(key)
		}
		return true
	})
}

// filesToProcess narrows the parallel lists of original and proxy files to the ones to check and transform.
// configDiagnostics belong to the first compiled file of a full build, so with any of them there is no subset
// whose diagnostics are the same.
func (b *incrementalBuild) filesToProcess(ctx context.Context, proxyProgram *compiler.Program, sourceFiles []*ast.SourceFile, proxyFiles []*ast.SourceFile, configDiagnostics []*ast.Diagnostic) ([]*ast.SourceFile, []*ast.SourceFile) {
	var old *incremental.Program
	if b.old != nil {
		old = b.old.proxy
	}
	b.proxy = b.newProgram(ctx, proxyProgram, old, true)
	if b.old == nil || len(configDiagnostics) > 0 {
		b.blocked = b.blocked || len(configDiagnostics) > 0
		return sourceFiles, proxyFiles
	}
	var subsetSources, subsetProxies []*ast.SourceFile
	for i, proxyFile := range proxyFiles {
		entry := b.old.files[proxyFile.FileName()]
		if entry == nil || !entry.Clean || !b.proxy.IsClean(proxyFile) || b.staleOutputs[proxyFile.FileName()] {
			subsetSources = append(subsetSources, sourceFiles[i])
			subsetProxies = append(subsetProxies, proxyFile)
		}
	}
	return subsetSources, subsetProxies
}

// declarationOutputPath is the d.ts output of a compiled file (ts.getOutputFileNames, which knows declarationDir).
func declarationOutputPath(program *compiler.Program, fileName string) string {
	return outputpaths.GetOutputDeclarationFileNameWorker(fileName, program.Options(), program)
}

// unchangedDeclaration is true when the declaration output fileName of the compiled file sourceFileName is on
// disk and already has this text.
func (b *incrementalBuild) unchangedDeclaration(sourceFileName string, fileName string, text string) bool {
	if b.old == nil || b.staleOutputs[sourceFileName] {
		return false
	}
	entry := b.old.files[sourceFileName]
	if entry == nil {
		return false
	}
	hash := entry.DtsHash
	if strings.HasSuffix(fileName, ".map") {
		hash = entry.DtsMapHash
	}
	return hash != "" && hash == incremental.ComputeHash(text, false)
}

// unchangedOutput is true when the file's output is on disk and already has this text.
func (b *incrementalBuild) unchangedOutput(fileName string, source string) bool {
	if b.old == nil || b.staleOutputs[fileName] {
		return false
	}
	entry := b.old.files[fileName]
	return entry != nil && entry.OutputHash == incremental.ComputeHash(source, false)
}

// prepareBeforeEvict precomputes input hashes/stats and import/macro metadata before replaced
// original ASTs are dropped or proxy ASTs are evicted during checkAndTransformFiles.
func (b *incrementalBuild) prepareBeforeEvict(program *compiler.Program, proxyProgram *compiler.Program, allSourceFiles []*ast.SourceFile, evictAllProxy bool) {
	if program == nil {
		return
	}
	var inputFiles []*ast.SourceFile
	var metaFiles []*ast.SourceFile
	if evictAllProxy {
		for _, sf := range program.GetSourceFiles() {
			if !sf.IsDeclarationFile || (proxyProgram != nil && proxyProgram.GetSourceFileByPath(sf.Path()) != sf) {
				inputFiles = append(inputFiles, sf)
			}
		}
		metaFiles = allSourceFiles
	} else if proxyProgram != nil && program != proxyProgram {
		for _, sf := range program.GetSourceFiles() {
			if proxyProgram.GetSourceFileByPath(sf.Path()) != sf {
				inputFiles = append(inputFiles, sf)
				metaFiles = append(metaFiles, sf)
			}
		}
	}
	if len(inputFiles) == 0 && len(metaFiles) == 0 {
		return
	}
	inputs := make([]upToDateInput, len(inputFiles))
	metas := make([]precomputedFileMeta, len(metaFiles))
	wg := core.NewWorkGroup(false)
	for i, sf := range inputFiles {
		wg.Queue(func() {
			stat, _ := readFileStatMeta(sf.FileName())
			inputs[i] = upToDateInput{FileName: sf.FileName(), Hash: incremental.ComputeHash(sf.Text(), false), Stat: stat}
		})
	}
	for i, sf := range metaFiles {
		wg.Queue(func() {
			metas[i] = precomputedFileMeta{
				imports:         extractImportUsage(program, sf),
				needsFullSource: fileNeedsFullSource(sf),
				affectsGlobal:   incremental.AffectsGlobalScope(sf),
			}
		})
	}
	wg.RunAndWait()
	if b.precomputedInputs == nil {
		b.precomputedInputs = make(map[string]upToDateInput, len(inputFiles))
	}
	for i, sf := range inputFiles {
		b.precomputedInputs[sf.FileName()] = inputs[i]
	}
	if b.precomputedMeta == nil {
		b.precomputedMeta = make(map[string]precomputedFileMeta, len(metaFiles))
	}
	for i, sf := range metaFiles {
		b.precomputedMeta[sf.FileName()] = metas[i]
	}
}

// commit makes this build the last good state. processed and results are the parallel lists of the files
// this build compiled.
func (b *incrementalBuild) commit(ctx context.Context, program *compiler.Program, proxyProgram *compiler.Program, sourceFiles []*ast.SourceFile, transformed map[string]string, processed []*ast.SourceFile, results []*fileResult, declarationWrites []declarationWrite, hasGlobalDiagnostics bool) {
	if b.blocked || hasGlobalDiagnostics {
		return
	}
	state := &incrementalState{
		key:             b.key,
		files:           make(map[string]*incrementalFile, len(sourceFiles)),
		rojoFingerprint: b.rojoFingerprint,
		rojoWarnings:    b.rojoWarnings,
		rojoConfigFiles: b.rojoConfigFiles,
	}
	for _, sourceFile := range sourceFiles {
		fileName := sourceFile.FileName()
		printed, reprinted := transformed[fileName]
		entry := &incrementalFile{Printed: printed, Reprinted: reprinted, Clean: true}
		if reprinted {
			entry.PrintedHash = incremental.ComputeHash(printed, false)
			entry.printedLoaded = true
		}
		if old := b.old; old != nil && old.files[fileName] != nil {
			entry.OutputHash = old.files[fileName].OutputHash
			entry.OutputStat = old.files[fileName].OutputStat
			entry.DtsHash = old.files[fileName].DtsHash
			entry.DtsStat = old.files[fileName].DtsStat
			entry.DtsMapHash = old.files[fileName].DtsMapHash
			entry.DtsMapStat = old.files[fileName].DtsMapStat
			if !b.pluginRan[fileName] {
				entry.Warnings = old.files[fileName].Warnings
			}
		}
		if b.pluginRan[fileName] {
			entry.Warnings = b.pluginWarnings[fileName]
		}
		state.files[fileName] = entry
	}
	var declarationHashes map[string]string
	if len(declarationWrites) > 0 {
		declarationHashes = make(map[string]string, len(declarationWrites))
		for _, write := range declarationWrites {
			declarationHashes[write.fileName] = incremental.ComputeHash(write.text, false)
		}
	}

	// the proxy's clean files are the ones compiled without a diagnostic, and whatever is not compiled
	isProcessed := make(map[*ast.SourceFile]bool, len(processed))
	declMaps := proxyProgram.Options().GetAreDeclarationMapsEnabled()
	statWG := core.NewWorkGroup(false)
	for i, file := range processed {
		isProcessed[file] = true
		entry := state.files[file.FileName()]
		entry.OutputHash = incremental.ComputeHash(results[i].source, false)
		outPath := b.pathTranslator.GetOutputPath(file.FileName())
		var declPath string
		if declarationHashes != nil {
			// a missing hash makes the output stale for the next build
			declPath = declarationOutputPath(proxyProgram, file.FileName())
			entry.DtsHash = declarationHashes[declPath]
			entry.DtsMapHash = declarationHashes[declPath+".map"]
		}
		statWG.Queue(func() {
			entry.OutputStat, _ = readFileStatMeta(outPath)
			if declPath != "" {
				if entry.DtsHash != "" {
					entry.DtsStat, _ = readFileStatMeta(declPath)
				}
				if declMaps && entry.DtsMapHash != "" {
					entry.DtsMapStat, _ = readFileStatMeta(declPath + ".map")
				}
			}
		})
		if len(results[i].preEmitDiagnostics) == 0 && len(results[i].transformDiagnostics) == 0 {
			b.proxy.MarkClean(file)
		} else {
			b.proxy.MarkNotClean(file)
			entry.Clean = false
		}
	}
	statWG.RunAndWait()
	for _, file := range proxyProgram.GetSourceFiles() {
		if !isProcessed[file] && state.files[file.FileName()] == nil {
			b.proxy.MarkClean(file)
		}
	}
	if b.original != nil {
		// the plugins' warnings are in the entries, and their other diagnostics block the commit, so what they ran
		// on is clean
		for _, file := range program.GetSourceFiles() {
			b.original.MarkClean(file)
		}
	}

	if b.session.Background {
		ctx = context.WithoutCancel(ctx)
		b.session.saving.Go(func() { b.save(ctx, program, proxyProgram, sourceFiles, isProcessed, state) })
	} else {
		b.save(ctx, program, proxyProgram, sourceFiles, isProcessed, state)
	}
}

// computeOriginalSignatures computes the original program's d.ts signatures for reprinted files and their
// dependents once the plugins are done with its checkers, so the checkers can be released before the proxy
// program is checked. Untouched non-dirty files copy their identical signature from the proxy program in save.
func (b *incrementalBuild) computeOriginalSignatures(ctx context.Context, transformed map[string]string) {
	if b.original == nil {
		return
	}
	if len(transformed) == 0 {
		return
	}
	dirtyRoots := make(map[tspath.Path]bool, len(transformed))
	for fileName := range transformed {
		if sf := b.program.GetSourceFile(fileName); sf != nil {
			dirtyRoots[sf.Path()] = true
		}
	}
	b.dirtyOrigPaths = dirtyRoots
	b.original.ComputeMissingSignaturesInClosure(ctx, dirtyRoots)
}

// save computes the d.ts signatures the next build compares with, writes the cache and keeps the state.
func (b *incrementalBuild) save(ctx context.Context, program *compiler.Program, proxyProgram *compiler.Program, sourceFiles []*ast.SourceFile, isProcessed map[*ast.SourceFile]bool, state *incrementalState) {
	b.proxy.ComputeMissingSignatures(ctx)
	if b.original != nil && b.original.GetProgram() != proxyProgram {
		b.original.CopyIdenticalSignatures(b.proxy)
		b.original.ComputeMissingSignatures(ctx)
	}

	// Assemble symbol-level metadata and collect newly emitted .d.ts stub blobs.
	symbols := make(map[string]*fileSymbolInfo, len(sourceFiles))
	dtsBlobs := map[string]string{}
	b.symMu.Lock()
	for _, origFile := range sourceFiles {
		fileName := origFile.FileName()
		var sym fileSymbolInfo
		if b.old != nil && b.old.symbols != nil && b.old.symbols[fileName] != nil {
			sym = *b.old.symbols[fileName]
		}
		proxyFile := proxyProgram.GetSourceFile(fileName)
		if pre, ok := b.precomputedMeta[fileName]; ok {
			sym.Imports = pre.imports
			sym.NeedsFullSource = pre.needsFullSource
			sym.AffectsGlobal = pre.affectsGlobal
		} else if isProcessed[proxyFile] || sym.Imports == nil && len(origFile.Imports()) > 0 || (b.old == nil || b.old.symbols == nil || b.old.symbols[fileName] == nil) {
			sym.Imports = extractImportUsage(program, origFile)
			sym.NeedsFullSource = fileNeedsFullSource(origFile)
			sym.AffectsGlobal = incremental.AffectsGlobalScope(origFile)
		}
		// A d.ts computed in this build replaces the stub, and one with a diagnostic leaves none: the importers
		// of the file then load its source. Keeping the old stub would serve the shape of the old text.
		if exp, ok := b.newProxyExports[fileName]; ok {
			sym.ProxyExports = exp
			sym.ProxyDtsHash = ""
		}
		if dts, ok := b.newProxyDts[fileName]; ok {
			h := incremental.ComputeHash(dts, false)
			sym.ProxyDtsHash = h
			dtsBlobs[h] = dts
		}
		if exp, ok := b.newOrigExports[fileName]; ok {
			sym.OrigExports = exp
			sym.OrigDtsHash = ""
		} else if b.original != nil && proxyFile == origFile && sym.ProxyExports != nil && (b.dirtyOrigPaths == nil || !b.dirtyOrigPaths[origFile.Path()]) {
			if sym.OrigExports == nil || b.newProxyExports[fileName] != nil {
				sym.OrigExports = sym.ProxyExports
				sym.OrigDtsHash = sym.ProxyDtsHash
			}
		}
		if dts, ok := b.newOrigDts[fileName]; ok {
			h := incremental.ComputeHash(dts, false)
			sym.OrigDtsHash = h
			dtsBlobs[h] = dts
		} else if _, computed := b.newOrigExports[fileName]; !computed && b.original != nil && proxyFile == origFile && sym.ProxyDtsHash != "" && (b.dirtyOrigPaths == nil || !b.dirtyOrigPaths[origFile.Path()]) {
			if sym.OrigDtsHash == "" || b.newProxyDts[fileName] != "" {
				sym.OrigDtsHash = sym.ProxyDtsHash
			}
		}
		symbols[fileName] = &sym
	}
	b.symMu.Unlock()
	state.symbols = symbols

	if b.cachePath != "" {
		if err := writeIncrementalCache(b.cachePath, b.blobDir, b.session, state, b.original, b.proxy, b.upToDateState(state), dtsBlobs); err != nil {
			// the next build compiles everything, as without a cache
			LogService.WriteLineIfVerbose("incremental: could not write the cache: " + err.Error())
			_ = os.Remove(b.cachePath)
			_ = os.Remove(incrementalSymbolsPath(b.cachePath))
		}
	}

	if b.original != nil {
		state.original = b.original.Detached()
	}
	state.proxy = b.proxy.Detached()
	b.session.state = state
}

// decoratorText is what a file says about its declarations outside of its d.ts. Plugins read the decorators
// of declarations in other files (isUserMacro), so changing one has to count as a change of shape.
func decoratorText(file *ast.SourceFile) string {
	var text strings.Builder
	var visit func(node *ast.Node) bool
	visit = func(node *ast.Node) bool {
		switch node.Kind {
		case ast.KindDecorator:
			text.WriteString(strings.TrimSpace(file.Text()[node.Pos():node.End()]))
			text.WriteByte('\n')
		case ast.KindClassDeclaration, ast.KindClassExpression, ast.KindModuleDeclaration, ast.KindModuleBlock, ast.KindMethodDeclaration,
			ast.KindPropertyDeclaration, ast.KindGetAccessor, ast.KindSetAccessor, ast.KindConstructor, ast.KindParameter,
			ast.KindVariableStatement, ast.KindVariableDeclarationList, ast.KindVariableDeclaration:
			node.ForEachChild(visit)
		}
		return false
	}
	file.AsNode().ForEachChild(visit)
	return text.String()
}

// incrementalKey covers everything outside the program's files that the output depends on. "" means the key
// could not be computed, so nothing can be reused.
func incrementalKey(fs vfs.FS, loaded *loadedConfig, data *transform.ProjectData, pathTranslator *rojo.PathTranslator, pluginEntries []map[string]any, outputs *projectOutputs) string {
	hash := sha256.New()
	writeString := func(label string, value string) { fmt.Fprintf(hash, "%s %d\n%s\n", label, len(value), value) }
	writeJSON := func(label string, value any) bool {
		text, err := json.Marshal(value, json.Deterministic(true))
		if err != nil {
			return false
		}
		writeString(label, string(text))
		return true
	}
	// the files are read at the end, all at once, and hashed in this order
	var keyFiles []string
	writeFile := func(path string) { keyFiles = append(keyFiles, path) }
	// a file copied to the output keeps its raw text in the key
	copied := map[string]bool{}
	for _, a := range outputs.assets {
		copied[projectPathKey(fs, a.input)] = true
	}
	// writeJSONFile writes the canonical form of a JSON file its readers parse (canonicalJSON): its whitespace,
	// and with comments its comments, don't change the key
	writeJSONFile := func(path string, comments bool) {
		text, ok := fs.ReadFile(path)
		if !ok {
			writeString("missing "+path, "")
			return
		}
		if !copied[projectPathKey(fs, path)] {
			if canonical, ok := canonicalJSON(text, comments); ok {
				writeString("json "+path, canonical)
				return
			}
		}
		writeString("file "+path, text)
	}

	writeString("goblox", gobloxCompilerIdentity())
	writeString("TYPETORCH_DEBUG_MACROS", os.Getenv("TYPETORCH_DEBUG_MACROS"))
	writeString("rootDir", pathTranslator.RootDir)

	// the options the output depends on: not the number of checkers, and not how the build logs or writes
	options := *loaded.config.CompilerOptions()
	options.Checkers = nil
	options.SingleThreaded = core.TSUnknown
	if !writeJSON("options", &options) {
		return ""
	}
	projectData := *data
	projectData.ProjectOptions.Verbose = false
	projectData.ProjectOptions.WriteOnlyChanged = false
	projectData.ProjectOptions.Watch = false
	projectData.ProjectOptions.UsePolling = false
	projectData.TransformersRan = false
	if !writeJSON("project", &projectData) || !writeJSON("plugins", pluginEntries) || !writeJSON("registered", RegisteredPlugins()) {
		return ""
	}

	// the TypeScript config parser skips comments too; the Rojo resolver, the plugin's $package and typetorch read
	// plain JSON, where a comment is an error. Lockfiles stay raw: they stand for what node_modules has.
	writeJSONFile(data.TsConfigPath, true)
	for _, extended := range loaded.config.ExtendedSourceFiles() {
		writeJSONFile(extended, true)
	}
	if data.RojoConfigPath != "" {
		writeJSONFile(data.RojoConfigPath, false)
	}
	writeJSONFile(nodepath.Join(data.ProjectPath, "typetorch.json"), false)
	// package.json and the lockfile can be above the project, in a monorepo
	for directory := data.ProjectPath; ; {
		writeJSONFile(nodepath.Join(directory, "package.json"), false)
		for _, lockfile := range packageLockfiles {
			writeFile(nodepath.Join(directory, lockfile))
		}
		parent := nodepath.Dirname(directory)
		if parent == directory {
			break
		}
		directory = parent
	}

	// a project file copied to the output is a nested Rojo project of the next build
	for _, key := range slices.Sorted(maps.Keys(outputs.assets)) {
		if input := outputs.assets[key].input; deploymentConfigRegex.MatchString(nodepath.Basename(input)) {
			writeFile(input)
		}
	}
	texts := make([]string, len(keyFiles))
	found := make([]bool, len(keyFiles))
	wg := core.NewWorkGroup(false)
	for i, path := range keyFiles {
		wg.Queue(func() { texts[i], found[i] = fs.ReadFile(path) })
	}
	wg.RunAndWait()
	for i, path := range keyFiles {
		if found[i] {
			writeString("file "+path, texts[i])
		} else {
			writeString("missing "+path, "")
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// gobloxCompilerIdentity is the compiler in the incremental key: the version and build settings, and the
// content of the executable (executableIdentity), not its path or dates. A copied or re-dated goblox keeps the
// cache; any other build of goblox, even of the same version and size, compiles everything.
func gobloxCompilerIdentity() string {
	identity := gobloxBuildSettings()
	if executable := executableIdentity(); executable != "" {
		identity += " " + executable
	}
	return identity
}

// gobloxBuildSettings is the version and the build settings that tell builds of goblox apart.
func gobloxBuildSettings() string {
	identity := core.Version()
	if info, ok := debug.ReadBuildInfo(); ok {
		identity += " " + info.Main.Version
		var settings strings.Builder
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" || setting.Key == "vcs.modified" || setting.Key == "-tags" {
				settings.WriteString(" " + setting.Value)
			}
		}
		identity += settings.String()
	}
	return identity
}

// gobloxBuildIdentity changes with the compiler, including a local build with the same version: the handoff
// compares it between processes (BuildIdentity). It uses the executable's size and time, which is cheap to
// read on every build.
func gobloxBuildIdentity() string {
	identity := gobloxBuildSettings()
	if executable, err := os.Executable(); err == nil {
		if stat, err := os.Stat(executable); err == nil {
			identity += fmt.Sprintf(" %d %d", stat.Size(), stat.ModTime().UnixNano())
		}
	}
	return identity
}

// The cache file: a magic line, the SHA-256 of the rest, then the JSON of incrementalCache. Anything else
// is no cache at all.
//
// 2: a state written before it can hold .d.ts stubs and export signatures older than their file's text
// (mini-builds of files whose importers changed too, d.ts diagnostics), which no build of this version trusts.
const incrementalCacheMagic = "goblox-incremental-2\n"

type incrementalCache struct {
	Key             string                      `json:"key"`
	Original        json.Value                  `json:"original,omitzero"`
	Proxy           json.Value                  `json:"proxy"`
	Files           map[string]*incrementalFile `json:"files"`
	Symbols         map[string]*fileSymbolInfo  `json:"symbols,omitzero"`
	RojoFingerprint string                      `json:"rojoFingerprint"`
	RojoWarnings    []string                    `json:"rojoWarnings,omitzero"`
	// UpToDate is what the next one-shot build needs to tell, without a program, that nothing changed
	UpToDate *upToDateState `json:"upToDate,omitzero"`
}

// incrementalBlobDir is where the plugins' printed texts of the cache file at cachePath go: a folder of the project's
// node_modules (node_modules/.cache/goblox/<cache>), which Rojo doesn't sync. It is "" without node_modules.
func incrementalBlobDir(data *transform.ProjectData, cachePath string) string {
	if info, err := os.Stat(data.NodeModulesPath); err != nil || !info.IsDir() {
		return ""
	}
	sum := sha256.Sum256([]byte(cachePath))
	return nodepath.Join(data.NodeModulesPath, ".cache", "goblox", hex.EncodeToString(sum[:8]))
}

// incrementalDtsBlobDir is the sibling directory for cached .d.ts stub blobs (node_modules/.cache/goblox-dts/<cache>),
// kept separate from blobDir so node_modules/.cache/goblox/<cache> contains only plugin-printed blobs.
func incrementalDtsBlobDir(blobDir string) string {
	if blobDir == "" {
		return ""
	}
	return nodepath.Join(nodepath.Dirname(nodepath.Dirname(blobDir)), "goblox-dts", nodepath.Basename(blobDir))
}

func writeIncrementalCache(path string, blobDir string, session *IncrementalSession, state *incrementalState, original *incremental.Program, proxy *incremental.Program, upToDate *upToDateState, dtsBlobs map[string]string) error {
	var files map[string]*incrementalFile
	if blobDir != "" {
		if err := writePrintedBlobs(blobDir, session, state, dtsBlobs); err != nil {
			return err
		}
		// the texts stay in the blobs; record stat metadata for fast validation in incremental mini-builds
		files = make(map[string]*incrementalFile, len(state.files))
		for fileName, entry := range state.files {
			if entry.Printed != "" || entry.PrintedHash != "" {
				stored := *entry
				stored.Printed = ""
				if stored.PrintedHash != "" {
					stored.PrintedStat, _ = readFileStatMeta(nodepath.Join(blobDir, stored.PrintedHash))
				}
				entry = &stored
			}
			files[fileName] = entry
		}
	} else {
		// the texts stay in the cache file
		files = make(map[string]*incrementalFile, len(state.files))
		for fileName, entry := range state.files {
			if entry.Reprinted && !entry.printedLoaded && entry.PrintedHash != "" {
				// the text is in a blob this build can't reach: the next build compiles the file
				continue
			}
			if entry.PrintedHash != "" {
				stored := *entry
				stored.PrintedHash = ""
				entry = &stored
			}
			files[fileName] = entry
		}
	}
	cache := incrementalCache{Key: state.key, Files: files, RojoFingerprint: state.rojoFingerprint, RojoWarnings: state.rojoWarnings, UpToDate: upToDate}
	buildInfoPath := strings.TrimSuffix(path, ".goblox"+nodepath.Extname(path)) + nodepath.Extname(path)
	var err error
	if original != nil {
		if cache.Original, err = original.MarshalState(buildInfoPath); err != nil {
			return err
		}
	}
	if cache.Proxy, err = proxy.MarshalState(buildInfoPath); err != nil {
		return err
	}
	body, err := json.Marshal(&cache, json.Deterministic(true))
	if err != nil {
		return err
	}
	if err := writeIncrementalSymbols(path, state.key, state.symbols); err != nil {
		return err
	}
	return writeIncrementalCacheBody(path, body)
}

type incrementalSymbolsFile struct {
	Key     string                     `json:"key"`
	Symbols map[string]*fileSymbolInfo `json:"symbols"`
}

func writeIncrementalSymbols(cachePath string, key string, symbols map[string]*fileSymbolInfo) error {
	symPath := incrementalSymbolsPath(cachePath)
	if symPath == "" {
		return nil
	}
	body, err := json.Marshal(&incrementalSymbolsFile{Key: key, Symbols: symbols}, json.Deterministic(true))
	if err != nil {
		return err
	}
	return writeIncrementalCacheBody(symPath, body)
}

func readIncrementalSymbols(cachePath string, key string) map[string]*fileSymbolInfo {
	symPath := incrementalSymbolsPath(cachePath)
	if symPath == "" {
		return nil
	}
	body, err := readIncrementalCacheBody(symPath)
	if err != nil {
		return nil
	}
	var sf incrementalSymbolsFile
	if json.Unmarshal(body, &sf) != nil || sf.Key != key {
		return nil
	}
	return sf.Symbols
}

// writeIncrementalCacheBody writes the cache file with body, through a temporary file.
func writeIncrementalCacheBody(path string, body []byte) error {
	sum := sha256.Sum256(body)
	contents := make([]byte, 0, len(incrementalCacheMagic)+hex.EncodedLen(len(sum))+1+len(body))
	contents = append(contents, incrementalCacheMagic...)
	contents = hex.AppendEncode(contents, sum[:])
	contents = append(contents, '\n')
	contents = append(contents, body...)

	temporary := fmt.Sprintf("%s.%d.tmp", path, time.Now().UnixNano())
	if err := outputFile(temporary, contents); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

// writePrintedBlobs writes the printed texts of state to blobDir and cached .d.ts stubs to the sibling
// dts blob directory, one file per text named by its hash, unless the session knows the blob is there,
// then deletes unreferenced blobs in each directory once they outnumber the live ones 2:1.
func writePrintedBlobs(blobDir string, session *IncrementalSession, state *incrementalState, dtsBlobs map[string]string) error {
	livePrinted := make(map[string]bool, len(state.files))
	liveDts := make(map[string]bool, len(state.symbols)*2)
	dtsDir := incrementalDtsBlobDir(blobDir)
	var errs []error
	var mu sync.Mutex
	wg := core.NewWorkGroup(false)
	queueWrite := func(dir string, name string, text string) {
		blob := nodepath.Join(dir, name)
		if session.knownBlob(blob) {
			return
		}
		wg.Queue(func() {
			if _, err := os.Stat(blob); err == nil {
				session.setKnownBlob(blob, true)
				return
			}
			temporary := fmt.Sprintf("%s.%d.tmp", blob, time.Now().UnixNano())
			err := outputFile(temporary, []byte(text))
			if err == nil {
				if err = os.Rename(temporary, blob); err != nil {
					_ = os.Remove(temporary)
				}
			}
			if err == nil {
				session.setKnownBlob(blob, true)
			} else {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	for _, entry := range state.files {
		if entry.PrintedHash == "" || livePrinted[entry.PrintedHash] {
			continue
		}
		livePrinted[entry.PrintedHash] = true
		if !entry.printedLoaded {
			continue
		}
		queueWrite(blobDir, entry.PrintedHash, entry.Printed)
	}
	if dtsDir != "" {
		for _, sym := range state.symbols {
			if sym == nil {
				continue
			}
			if sym.OrigDtsHash != "" {
				k := dtsBlobKey(sym.OrigDtsHash)
				if !liveDts[k] {
					liveDts[k] = true
					if text, ok := dtsBlobs[sym.OrigDtsHash]; ok {
						queueWrite(dtsDir, k, text)
					}
				}
			}
			if sym.ProxyDtsHash != "" {
				k := dtsBlobKey(sym.ProxyDtsHash)
				if !liveDts[k] {
					liveDts[k] = true
					if text, ok := dtsBlobs[sym.ProxyDtsHash]; ok {
						queueWrite(dtsDir, k, text)
					}
				}
			}
		}
	}
	wg.RunAndWait()
	if len(errs) > 0 {
		return errs[0]
	}

	if err := gcBlobDir(blobDir, livePrinted, session); err != nil {
		return err
	}
	if dtsDir != "" {
		_ = gcBlobDir(dtsDir, liveDts, session)
	}
	return nil
}

// gcBlobDir deletes unreferenced blobs in dir once total entries exceed twice the live count.
func gcBlobDir(dir string, live map[string]bool, session *IncrementalSession) error {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(entries) > 2*len(live) {
		for _, entry := range entries {
			if !live[entry.Name()] {
				blob := nodepath.Join(dir, entry.Name())
				_ = os.Remove(blob)
				if session != nil {
					session.setKnownBlob(blob, false)
				}
			}
		}
	}
	return nil
}

// readIncrementalCache returns nil for a missing, corrupt or old cache, or one with another key.
func readIncrementalCache(path string, key string, loaded *loadedConfig, program *compiler.Program) *incrementalState {
	state, err := parseIncrementalCache(path, key, loaded, program)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			LogService.WriteLineIfVerbose("incremental: compiling everything: " + err.Error())
		}
		return nil
	}
	return state
}

// readIncrementalCacheBody returns the JSON of the cache file at path, checked.
func readIncrementalCacheBody(path string) ([]byte, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text, found := bytes.CutPrefix(contents, []byte(incrementalCacheMagic))
	if !found {
		return nil, errors.New("the cache is from another version")
	}
	checksum, body, found := bytes.Cut(text, []byte("\n"))
	sum := sha256.Sum256(body)
	if !found || string(checksum) != hex.EncodeToString(sum[:]) {
		return nil, errors.New("the cache is corrupt")
	}
	return body, nil
}

func parseIncrementalCache(path string, key string, loaded *loadedConfig, program *compiler.Program) (*incrementalState, error) {
	body, err := readIncrementalCacheBody(path)
	if err != nil {
		return nil, err
	}
	var cache incrementalCache
	if unmarshalErr := json.Unmarshal(body, &cache); unmarshalErr != nil {
		return nil, unmarshalErr
	}
	if cache.Key != key {
		return nil, errors.New("the options, the project files or goblox changed")
	}
	symbols := cache.Symbols
	if len(symbols) == 0 {
		symbols = readIncrementalSymbols(path, key)
	}
	state := &incrementalState{key: cache.Key, files: cache.Files, symbols: symbols, rojoFingerprint: cache.RojoFingerprint, rojoWarnings: cache.RojoWarnings}
	if state.files == nil {
		return nil, errors.New("the cache is corrupt")
	}
	for fileName, entry := range state.files {
		if entry == nil {
			return nil, errors.New("the cache is corrupt: " + fileName)
		}
	}
	host := program.Host()
	if len(cache.Original) > 0 {
		if state.original, err = incremental.UnmarshalState(cache.Original, loaded.config, host); err != nil {
			return nil, err
		}
	}
	if state.proxy, err = incremental.UnmarshalState(cache.Proxy, loaded.config, host); err != nil {
		return nil, err
	}
	return state, nil
}

var _ = tspath.Path("")
