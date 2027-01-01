package project

// The no-change build of a one-shot build, without the program. Creating the program (reading, parsing and
// resolving every file, @rbxts/types included) is most of what a build that has nothing to compile costs. The last
// good build saves what the next process needs to tell that nothing changed without it: the tsconfig's root files,
// every file of the program with the hash of its text, the type root folders, and the outputs of the program's
// files. tsc --build's up-to-date check compares the same: the root files and the program's files.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/execute/incremental"
	"github.com/microsoft/typescript-go/internal/json"
	"github.com/microsoft/typescript-go/internal/roblox/rojo"
	"github.com/microsoft/typescript-go/internal/roblox/transform"
	"github.com/microsoft/typescript-go/internal/tspath"
	"github.com/microsoft/typescript-go/internal/vfs"
	"github.com/zeebo/xxh3"
)

// upToDateState is what the last good build saves for tryUpToDate.
type upToDateState struct {
	// RootFiles are the tsconfig's files, in order
	RootFiles []string `json:"rootFiles"`
	// Inputs are the files of the program, with the hash of their text
	Inputs []upToDateInput `json:"inputs"`
	// PackageFiles are the package.json files module resolution can read for the program's files in node_modules,
	// from each file's folder up to its node_modules folder, with an empty hash when there is none
	PackageFiles []upToDateInput `json:"packageFiles"`
	// TypeRoots are the entries of each type root folder, where the automatic type packages are found
	TypeRoots []typeRootListing `json:"typeRoots"`
	// Emitted are the outputs of the program's files (projectOutputs.emitted)
	Emitted []emittedOutput `json:"emitted"`
	// SourceFiles are the compiled files, with their declaration output when the build emits them
	SourceFiles []upToDateSource `json:"sourceFiles"`
}

type upToDateInput struct {
	FileName string       `json:"fileName"`
	Hash     string       `json:"hash"`
	Stat     fileStatMeta `json:"stat,omitzero"`
}

type upToDateSource struct {
	FileName    string `json:"fileName"`
	Declaration string `json:"declaration,omitzero"`
}

type typeRootListing struct {
	Dir     string   `json:"dir"`
	Names   []string `json:"names,omitzero"`
	Missing bool     `json:"missing,omitzero"`
}

// upToDateCache is the part of incrementalCache that tryUpToDate reads.
type upToDateCache struct {
	Key          string                      `json:"key"`
	Files        map[string]*incrementalFile `json:"files"`
	RojoWarnings []string                    `json:"rojoWarnings,omitzero"`
	UpToDate     *upToDateState              `json:"upToDate,omitzero"`
}

// upToDateState is the state for tryUpToDate after this build, nil when the next build couldn't be a no-change
// build anyway (a file with diagnostics) or the program decides more than the state describes (no type roots, so
// TypeScript looks for node_modules/@types in every parent folder).
func (b *incrementalBuild) upToDateState(state *incrementalState) *upToDateState {
	program := b.program
	if program == nil || len(program.Options().TypeRoots) == 0 {
		return nil
	}
	for _, entry := range state.files {
		if !entry.Clean {
			return nil
		}
	}
	// the no-change build (refreshUpToDate) has the last build's programs, which upToDate found to be the same
	base := cmp.Or(b.original, b.proxy)
	if base == nil && b.old != nil {
		base = cmp.Or(b.old.original, b.old.proxy)
	}
	if base == nil || base.HasChangedFiles() {
		return nil
	}

	result := &upToDateState{
		RootFiles: program.CommandLine().FileNames(),
		Emitted:   b.outputs.emitted,
		TypeRoots: listTypeRoots(program.Options(), program.GetCurrentDirectory()),
	}
	files := program.GetSourceFiles()
	result.Inputs = make([]upToDateInput, len(files))
	wg := core.NewWorkGroup(false)
	for i, file := range files {
		wg.Queue(func() {
			if pre, ok := b.precomputedInputs[file.FileName()]; ok {
				result.Inputs[i] = pre
				return
			}
			stat, _ := readFileStatMeta(file.FileName())
			result.Inputs[i] = upToDateInput{FileName: file.FileName(), Hash: incremental.ComputeHash(file.Text(), false), Stat: stat}
		})
	}
	wg.RunAndWait()
	result.PackageFiles = packageFiles(result.Inputs)
	for _, sourceFile := range b.sourceFiles {
		source := upToDateSource{FileName: sourceFile.FileName()}
		if b.pathTranslator.Declaration {
			source.Declaration = declarationOutputPath(program, sourceFile.FileName())
		}
		result.SourceFiles = append(result.SourceFiles, source)
	}
	return result
}

// refreshUpToDate is for the no-change build with the program: what tryUpToDate compares changed without changing
// the program (a package.json or a type root folder), so this build saves the state the next one compares with.
// The rest of the cache stays as the last good build wrote it.
func (b *incrementalBuild) refreshUpToDate() {
	if b.cachePath == "" || !b.session.Persist || b.session.Memory || b.old == nil {
		return
	}
	upToDate := b.upToDateState(b.old)
	if upToDate == nil {
		return
	}
	body, err := readIncrementalCacheBody(b.cachePath)
	if err != nil {
		return
	}
	var cache map[string]json.Value
	if json.Unmarshal(body, &cache) != nil {
		return
	}
	text, err := json.Marshal(upToDate, json.Deterministic(true))
	if err != nil || bytes.Equal(cache["upToDate"], text) {
		return
	}
	cache["upToDate"] = text
	if body, err = json.Marshal(cache, json.Deterministic(true)); err != nil {
		return
	}
	if err := writeIncrementalCacheBody(b.cachePath, body); err != nil {
		LogService.WriteLineIfVerbose("incremental: could not write the cache: " + err.Error())
	}
}

// packageFiles hashes the package.json files that module resolution can read for the inputs in node_modules: the
// folders between each input and its node_modules folder. A package's types or exports field decides which of its
// files the program has.
func packageFiles(inputs []upToDateInput) []upToDateInput {
	seen := map[string]bool{}
	var files []upToDateInput
	for _, input := range inputs {
		if !strings.Contains(input.FileName, "/node_modules/") {
			continue
		}
		for directory := tspath.GetDirectoryPath(input.FileName); tspath.GetBaseFileName(directory) != "node_modules"; directory = tspath.GetDirectoryPath(directory) {
			if seen[directory] {
				break
			}
			seen[directory] = true
			files = append(files, upToDateInput{FileName: tspath.CombinePaths(directory, "package.json")})
		}
	}
	wg := core.NewWorkGroup(false)
	for i := range files {
		wg.Queue(func() {
			if h, ok := hashOSFile(files[i].FileName); ok {
				files[i].Hash = h
			}
		})
	}
	wg.RunAndWait()
	return files
}

// listTypeRoots lists the type root folders of options.
func listTypeRoots(options *core.CompilerOptions, cwd string) []typeRootListing {
	var listings []typeRootListing
	for _, root := range options.TypeRoots {
		listing := typeRootListing{Dir: tspath.GetNormalizedAbsolutePath(root, cwd)}
		entries, err := os.ReadDir(listing.Dir)
		if err != nil {
			listing.Missing = true
		}
		for _, entry := range entries {
			listing.Names = append(listing.Names, entry.Name())
		}
		listings = append(listings, listing)
	}
	return listings
}

// tryUpToDate is the no-change build of a one-shot build (compileFilesPrinting's upToDate), decided without the
// program from what the last good build saved: the same key, root files, type root folders, program files and
// outputs. Then it reports and writes what the no-change build with the program would. ok is false when it can't
// tell, and then it did nothing: the build goes on as without it.
func tryUpToDate(ctx context.Context, fs vfs.FS, loaded *loadedConfig, data *transform.ProjectData, configPaths map[string]bool, opts BuildOptions) (result *EmitResult, ok bool, err error) {
	session := opts.Incremental
	compilerOptions := loaded.config.CompilerOptions()
	// a watch session has a program to compare with, and its own state
	if session == nil || !session.Persist || session.Memory || session.state != nil || opts.Watch != nil || opts.SourceFileCache != nil {
		return nil, false, nil
	}
	if !incrementalEligible(opts, data, compilerOptions) || !compilerOptions.IsIncremental() || transform.DiagnosticService.HasErrors() {
		return nil, false, nil
	}
	pathTranslator := createPathTranslator(loaded.config, data.ProjectOptions.Luau)
	if validateProjectOutputs(pathTranslator, compilerOptions) != nil {
		return nil, false, nil
	}
	cachePath := incrementalCachePath(pathTranslator.BuildInfoOutputPath)
	if cachePath == "" {
		return nil, false, nil
	}
	body, readErr := readIncrementalCacheBody(cachePath)
	if readErr != nil {
		return nil, false, nil
	}
	var cache upToDateCache
	if json.Unmarshal(body, &cache) != nil || cache.UpToDate == nil || cache.Files == nil {
		return nil, false, nil
	}
	saved := cache.UpToDate
	if !slices.Equal(saved.RootFiles, loaded.config.FileNames()) {
		return nil, false, nil
	}

	outputs, badName, outputsErr := collectProjectOutputs(fs, saved.Emitted, compilerOptions, data, pathTranslator, configPaths, false)
	if outputsErr != nil || badName {
		return nil, false, nil
	}
	if compilerOptions.BaseUrl != "" || compilerOptions.Paths != nil {
		// a declaration asset's module specifiers are resolved with the program (transformPaths)
		for _, a := range outputs.assets {
			if tspath.IsDeclarationFileName(a.input) {
				return nil, false, nil
			}
		}
	}
	entries := pluginEntries(loaded.config, loaded.host.fs, loaded.host.cwd)
	if key := incrementalKey(fs, loaded, data, pathTranslator, entries, outputs); key == "" || key != cache.Key {
		return nil, false, nil
	}
	for _, source := range saved.SourceFiles {
		if entry := cache.Files[source.FileName]; entry == nil || !entry.Clean {
			return nil, false, nil
		}
	}
	if !slices.EqualFunc(saved.TypeRoots, listTypeRoots(compilerOptions, loaded.host.cwd), func(a, b typeRootListing) bool {
		return a.Dir == b.Dir && a.Missing == b.Missing && slices.Equal(a.Names, b.Names)
	}) {
		return nil, false, nil
	}
	changedInputs, missingInput := diffInputs(fs, saved.Inputs)
	if missingInput || len(changedInputs) > 16 {
		return nil, false, nil
	}
	if !slices.Equal(saved.PackageFiles, packageFiles(saved.Inputs)) || !upToDateOutputs(saved, cache.Files, pathTranslator, compilerOptions) {
		return nil, false, nil
	}
	if len(changedInputs) > 0 {
		return tryIncrementalMiniBuild(ctx, fs, loaded, data, opts, pathTranslator, outputs, cachePath, body, entries, changedInputs)
	}

	savedWarnings, found := savedWarningsWithoutProgram(fs, cache.Files, nil)
	if !found {
		return nil, false, nil
	}

	// compileFilesPrinting's no-change build, then the end of build
	LogService.WriteLineIfVerbose("incremental: nothing changed, without a program")
	session.lastCompiled = 0
	session.lastWithoutProgram = true
	session.cachePath = cachePath
	if err := copyInclude(data); err != nil {
		return nil, true, err
	}
	for _, warning := range cache.RojoWarnings {
		LogService.Warn(warning)
	}
	_, errs := pluginsForEntries(entries)
	reportPluginErrors(errs)
	transform.DiagnosticService.AddDiagnostics(savedWarnings)
	result = &EmitResult{Diagnostics: transform.DiagnosticService.Flush()}
	if err := syncProjectOutputs(fs, nil, outputs, true); err != nil {
		return nil, true, err
	}
	return result, true, nil
}

var hashBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

// hashOSFile hashes the file at path with xxh3.Hash128 using a pooled byte buffer (zero string copy).
func hashOSFile(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	bp := hashBufPool.Get().(*[]byte)
	defer hashBufPool.Put(bp)
	buf := *bp
	h := xxh3.New()
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", false
		}
	}
	sum := h.Sum128().Bytes()
	return hex.EncodeToString(sum[:]), true
}

// diffInputs returns the input files whose text hash changed and whether any input could not be read.
func diffInputs(fs vfs.FS, inputs []upToDateInput) (changed []string, missing bool) {
	// 0 = unchanged, 1 = changed, 2 = missing/unreadable
	status := make([]uint8, len(inputs))
	nowNano := time.Now().UnixNano()
	useOS := isRealOSFS(fs)
	wg := core.NewWorkGroup(false)
	for i, input := range inputs {
		wg.Queue(func() {
			if useOS {
				if input.Stat.matchesUnracy(input.FileName, nowNano) {
					return
				}
				if !isCompatRewrittenPath(input.FileName) {
					if h, ok := hashOSFile(input.FileName); ok {
						if h != input.Hash {
							status[i] = 1
						}
						return
					}
				}
			}
			text, ok := fs.ReadFile(input.FileName)
			if !ok {
				status[i] = 2
				return
			}
			if incremental.ComputeHash(text, false) != input.Hash {
				status[i] = 1
			}
		})
	}
	wg.RunAndWait()
	for i, st := range status {
		if st == 2 {
			return nil, true
		}
		if st == 1 {
			changed = append(changed, inputs[i].FileName)
		}
	}
	return changed, false
}

// upToDateOutputs is staleOutputs without the program: whether every compiled file's outputs are what the last
// good build wrote.
func upToDateOutputs(saved *upToDateState, files map[string]*incrementalFile, pathTranslator *rojo.PathTranslator, options *core.CompilerOptions) bool {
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
	stale := make([]bool, len(saved.SourceFiles))
	wg := core.NewWorkGroup(false)
	for i, source := range saved.SourceFiles {
		entry := files[source.FileName]
		wg.Queue(func() {
			stale[i] = isStale(pathTranslator.GetOutputPath(source.FileName), entry.OutputHash, entry.OutputStat)
			if !stale[i] && source.Declaration != "" {
				stale[i] = isStale(source.Declaration, entry.DtsHash, entry.DtsStat) || declarationMaps && isStale(source.Declaration+".map", entry.DtsMapHash, entry.DtsMapStat)
			}
		})
	}
	wg.RunAndWait()
	return !slices.Contains(stale, true)
}
