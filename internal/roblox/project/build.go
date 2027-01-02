package project

// Port of CLI/commands/build.ts (findTsConfigPath), Project/classes/ProjectBuild.ts,
// Project/functions/getParsedCommandLine.ts, createPathTranslator.ts, getProjectOutputs.ts and
// Shared/util/findAncestorDir.ts, for a single project: goblox does not build project references and
// has no watch mode or incremental builds yet, so every build is a cold build of the root project.

import (
	"context"
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/compiler"
	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/outputpaths"
	"github.com/microsoft/typescript-go/internal/roblox/diagnostics"
	"github.com/microsoft/typescript-go/internal/roblox/nodepath"
	"github.com/microsoft/typescript-go/internal/roblox/readahead"
	"github.com/microsoft/typescript-go/internal/roblox/rojo"
	"github.com/microsoft/typescript-go/internal/roblox/transform"
	"github.com/microsoft/typescript-go/internal/tsoptions"
	"github.com/microsoft/typescript-go/internal/tspath"
	"github.com/microsoft/typescript-go/internal/vfs"
	"github.com/microsoft/typescript-go/internal/vfs/cachedvfs"
)

// BuildOptions configures Build.
type BuildOptions struct {
	// Project is the `-p` flag: a tsconfig.json, or a folder at or below the one that contains it.
	// Defaults to ".".
	Project string
	// CurrentDirectory resolves relative paths. Defaults to the process's working directory.
	CurrentDirectory string
	// FS defaults to DefaultFS(). Outputs are always written to the OS file system.
	FS vfs.FS
	// Overrides are the explicit CLI options; they win over the tsconfig's "rbxts" options.
	Overrides PartialProjectOptions
	// KeepGoing transforms and writes every file without errors, instead of stopping at the first file
	// with an error as roblox-ts does. The fixture harness uses it so one unported construct does not
	// hide the results of the other files.
	KeepGoing bool
	// Checkers and SingleThreaded are as in LoadOptions.
	Checkers       int
	SingleThreaded bool
	// SourceFileCache, when set, keeps parsed and bound source files between builds (watch mode).
	SourceFileCache *SourceFileCache
	// VerifySourceFiles reads every file SourceFileCache would reuse and compares its text, instead of
	// trusting an unchanged modification time and size.
	VerifySourceFiles bool
	// Incremental, when set, compiles only what changed since the last good build of the session.
	Incremental *IncrementalSession
	// EmitFirst writes the outputs of the files without errors and reports the errors afterwards, instead of
	// blocking the emit (`--emitFirst`, watch mode only). What a build with errors writes is not part of
	// the incremental state, so those files are compiled again by the next build.
	EmitFirst bool
	// Watch, when set, receives what the build read (watch mode polls only that).
	Watch *WatchList
}

// CLIError is CLI/errors/CLIError.ts.
type CLIError struct{ Message string }

func (e *CLIError) Error() string { return e.Message }

// FindTsConfigPath is the tsconfig.json a build of projectPath (the -p flag) from cwd uses.
func FindTsConfigPath(fs vfs.FS, cwd string, projectPath string) (string, error) {
	return findTsConfigPath(fs, cwd, projectPath, nil)
}

// BuildIdentity changes with the compiler, including a local build with the same version: two processes
// with the same identity are the same executable.
func BuildIdentity() string {
	return gobloxBuildIdentity()
}

// findTsConfigPath is build.ts findTsConfigPath. Every tsconfig.json it looked for goes to watch, so a
// watcher sees one being created.
func findTsConfigPath(fs vfs.FS, cwd string, projectPath string, watch *WatchList) (string, error) {
	tsConfigPath := nodepath.Resolve(cwd, projectPath)
	if !fs.FileExists(tsConfigPath) {
		// ts.findConfigFile
		found := ""
		for directory := tsConfigPath; ; {
			candidate := nodepath.Join(directory, "tsconfig.json")
			watch.addFile(candidate)
			if fs.FileExists(candidate) {
				found = candidate
				break
			}
			parent := nodepath.Dirname(directory)
			if parent == directory {
				break
			}
			directory = parent
		}
		if found == "" {
			return "", &CLIError{Message: "Unable to find tsconfig.json!"}
		}
		tsConfigPath = found
	}
	watch.addFile(tsConfigPath)
	return nodepath.Resolve(cwd, tsConfigPath), nil
}

// findAncestorDir is Shared/util/findAncestorDir.ts.
func findAncestorDir(dirs []string) string {
	for i, dir := range dirs {
		dir = nodepath.Normalize(dir)
		if !strings.HasSuffix(dir, "/") {
			dir += "/"
		}
		dirs[i] = dir
	}
	currentDir := dirs[0]
	for {
		all := true
		for _, dir := range dirs {
			if !strings.HasPrefix(dir, currentDir) {
				all = false
				break
			}
		}
		if all {
			return currentDir
		}
		// keep a directory boundary so src-extra cannot match src
		currentDir = nodepath.Join(currentDir, "..", "/")
	}
}

// projectPathKey is ProjectGraph.ts projectPathKey.
func projectPathKey(fs vfs.FS, filePath string) string {
	return tspath.GetCanonicalFileName(nodepath.Normalize(filePath), fs.UseCaseSensitiveFileNames())
}

// createPathTranslator is the path translator of ProjectGraph.ts for a parsed config.
func createPathTranslator(config *tsoptions.ParsedCommandLine, luau bool) *rojo.PathTranslator {
	compilerOptions := config.CompilerOptions()
	rootDir := findAncestorDir(append([]string{config.CommonSourceDirectory()}, getRootDirs(compilerOptions)...))
	buildInfoPath := outputpaths.GetBuildInfoFileName(compilerOptions, tspath.ComparePathsOptions{
		UseCaseSensitiveFileNames: config.UseCaseSensitiveFileNames(),
		CurrentDirectory:          config.GetCurrentDirectory(),
	})
	if buildInfoPath != "" {
		buildInfoPath = nodepath.Normalize(buildInfoPath)
	}
	return rojo.NewPathTranslator(rootDir, nodepath.Normalize(compilerOptions.OutDir), buildInfoPath, compilerOptions.GetEmitDeclarations(), luau)
}

// isSolutionConfig is ts.isSolutionConfig.
func isSolutionConfig(config *tsoptions.ParsedCommandLine) bool {
	return len(config.FileNames()) == 0 && len(config.ProjectReferences()) > 0
}

// mapReferencePaths is ProjectGraph.ts mapReferencePaths for the root project: the import path of every
// file of the (transitively) referenced projects. Referenced projects are not built; build them first.
func mapReferencePaths(fs vfs.FS, cwd string, root *tsoptions.ParsedCommandLine, projectOptions func(own PartialProjectOptions) transform.ProjectOptions, watch *WatchList) (map[string]string, error) {
	paths := map[string]string{}
	visited := map[string]bool{}

	var visit func(configPath string) error
	visit = func(configPath string) error {
		key := projectPathKey(fs, configPath)
		if visited[key] {
			return nil
		}
		visited[key] = true

		watch.addFile(configPath)
		loaded, errs := loadConfig(LoadOptions{Project: configPath, CurrentDirectory: cwd, FS: fs})
		if loaded != nil {
			for _, extended := range loaded.config.ExtendedSourceFiles() {
				watch.addFile(extended)
			}
		}
		if len(errs) > 0 {
			return &diagnostics.DiagnosticError{Diagnostics: errs}
		}
		config := loaded.config
		for _, reference := range config.ResolvedProjectReferencePaths() {
			if err := visit(reference); err != nil {
				return err
			}
		}
		if isSolutionConfig(config) {
			return nil
		}

		own, err := readProjectOptions(loaded.host, configPath, map[string]PartialProjectOptions{})
		if err != nil {
			return err
		}
		compilerOptions := config.CompilerOptions()
		if compilerOptions.Composite.IsTrue() && compilerOptions.RootDir == "" {
			compilerOptions.RootDir = nodepath.Dirname(configPath)
		}
		translator := createPathTranslator(config, projectOptions(own).Luau)

		for _, fileName := range config.FileNames() {
			if tspath.IsDeclarationFileName(fileName) && !transform.IsPathDescendantOf(fileName, translator.RootDir) {
				continue
			}

			outputPath := translator.GetImportPath(fileName, false)
			paths[projectPathKey(fs, fileName)] = outputPath

			if !tspath.IsDeclarationFileName(fileName) && !strings.HasSuffix(fileName, ".json") {
				declarationPath := outputpaths.GetOutputDeclarationFileNameWorker(fileName, compilerOptions, config)
				paths[projectPathKey(fs, declarationPath)] = outputPath
			}
		}
		return nil
	}

	for _, reference := range root.ResolvedProjectReferencePaths() {
		if err := visit(reference); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// projectOutputs is getProjectOutputs.ts ProjectOutputs.
type projectOutputs struct {
	roots []string
	// files maps the key of every output path the build owns to its input ("" for owned outputs
	// without an input, such as build info).
	files  map[string]string
	assets map[string]asset
	// emitted are the outputs of the program's files, in order: what the outputs need the program for
	emitted []emittedOutput
}

type asset struct{ input, output string }

// emittedOutput is an output of a program file.
type emittedOutput struct {
	Output string `json:"output"`
	Input  string `json:"input"`
}

func getOutputRoots(pathTranslator *rojo.PathTranslator, compilerOptions *core.CompilerOptions) []string {
	roots := []string{pathTranslator.OutDir}
	if compilerOptions.GetEmitDeclarations() && compilerOptions.DeclarationDir != "" {
		declarationDir := nodepath.Normalize(compilerOptions.DeclarationDir)
		if declarationDir != roots[0] {
			roots = append(roots, declarationDir)
		}
	}
	return roots
}

// addWatchedSources adds the source folders and the output folders of compilerOptions to watch.
func addWatchedSources(watch *WatchList, compilerOptions *core.CompilerOptions) {
	for _, dir := range getRootDirs(compilerOptions) {
		watch.addDir(dir)
	}
	watch.addIgnored(compilerOptions.OutDir)
	if compilerOptions.GetEmitDeclarations() {
		watch.addIgnored(compilerOptions.DeclarationDir)
	}
}

func validateProjectOutputs(pathTranslator *rojo.PathTranslator, compilerOptions *core.CompilerOptions) error {
	for _, root := range getOutputRoots(pathTranslator, compilerOptions) {
		for _, source := range getRootDirs(compilerOptions) {
			if transform.IsPathDescendantOf(source, root) {
				return &diagnostics.ProjectError{Message: `Output directory "` + root + `" contains source directory "` + source + `".`}
			}
		}
	}
	return nil
}

var deploymentConfigRegex = regexp.MustCompile(`^.+\.project\.json$`)

func getProjectOutputs(fs vfs.FS, program *compiler.Program, data *transform.ProjectData, pathTranslator *rojo.PathTranslator, configPaths map[string]bool) (*projectOutputs, error) {
	outputs, _, err := collectProjectOutputs(fs, programOutputs(program, data, pathTranslator), program.Options(), data, pathTranslator, configPaths, true)
	return outputs, err
}

// programOutputs are the outputs of the program's files.
func programOutputs(program *compiler.Program, data *transform.ProjectData, pathTranslator *rojo.PathTranslator) []emittedOutput {
	compilerOptions := program.Options()
	var emitted []emittedOutput
	addOutput := func(output string, input string) { emitted = append(emitted, emittedOutput{output, input}) }
	// imports can pull sources into the program even when files or exclude omit them
	for _, sourceFile := range program.GetSourceFiles() {
		if !program.SourceFileMayBeEmitted(sourceFile, false) {
			continue
		}
		fileName := sourceFile.FileName()
		if strings.HasSuffix(fileName, ".json") {
			continue
		}
		addOutput(pathTranslator.GetOutputPath(fileName), fileName)
		if data.ProjectOptions.WriteTransformedFiles && len(PluginEntries(program)) > 0 {
			addOutput(pathTranslator.GetOutputTransformedPath(fileName), fileName)
		}
		// ts.getOutputFileNames, which knows declarationDir
		if pathTranslator.Declaration && !tspath.IsDeclarationFileName(fileName) {
			declarationPath := outputpaths.GetOutputDeclarationFileNameWorker(fileName, compilerOptions, program)
			addOutput(declarationPath, fileName)
			if compilerOptions.GetAreDeclarationMapsEnabled() {
				addOutput(declarationPath+".map", fileName)
			}
		}
	}
	return emitted
}

// collectProjectOutputs is getProjectOutputs with the outputs of the program's files given. checkNames reports
// the assets with a file name roblox-ts warns about; without it, badName is whether there is one.
func collectProjectOutputs(fs vfs.FS, emitted []emittedOutput, compilerOptions *core.CompilerOptions, data *transform.ProjectData, pathTranslator *rojo.PathTranslator, configPaths map[string]bool, checkNames bool) (outputs *projectOutputs, badName bool, err error) {
	outputs = &projectOutputs{
		roots:   getOutputRoots(pathTranslator, compilerOptions),
		files:   map[string]string{},
		assets:  map[string]asset{},
		emitted: emitted,
	}

	addOutput := func(output string, input string) {
		key := projectPathKey(fs, output)
		if previous, ok := outputs.files[key]; ok && previous != input && err == nil {
			err = &diagnostics.ProjectError{Message: `Files "` + previous + `" and "` + input + `" both emit to "` + output + `".`}
		}
		outputs.files[key] = input
	}

	for _, output := range emitted {
		addOutput(output.Output, output.Input)
	}

	excluded := outputs.roots
	if !isPackageProject(data) {
		excluded = append(excluded[:len(excluded):len(excluded)], data.ProjectOptions.IncludePath)
	}
	buildInfoPath, cachePath, symbolsPath := "", "", ""
	if pathTranslator.BuildInfoOutputPath != "" {
		buildInfoPath = projectPathKey(fs, pathTranslator.BuildInfoOutputPath)
		rawCachePath := incrementalCachePath(pathTranslator.BuildInfoOutputPath)
		cachePath = projectPathKey(fs, rawCachePath)
		symbolsPath = projectPathKey(fs, incrementalSymbolsPath(rawCachePath))
	}

	var walkFile func(input string)
	walkFile = func(input string) {
		for _, root := range excluded {
			if transform.IsPathDescendantOf(input, root) {
				return
			}
		}
		// a composite root can include deployment configs beside tsconfig, not just source assets
		isDeploymentConfig := nodepath.Dirname(input) == data.ProjectPath && deploymentConfigRegex.MatchString(nodepath.Basename(input))
		if configPaths[projectPathKey(fs, input)] || (buildInfoPath != "" && (projectPathKey(fs, input) == buildInfoPath || projectPathKey(fs, input) == cachePath || projectPathKey(fs, input) == symbolsPath)) || isDeploymentConfig {
			return
		}
		if strings.HasSuffix(input, ".ts") || strings.HasSuffix(input, ".tsx") {
			if !tspath.IsDeclarationFileName(input) || !pathTranslator.Declaration {
				return
			}
		}
		if checkNames {
			checkFileName(input)
		} else if _, ok := FILENAME_WARNINGS[nodepath.Basename(input)]; ok {
			badName = true
		}
		output := pathTranslator.GetOutputPath(input)
		addOutput(output, input)
		outputs.assets[projectPathKey(fs, output)] = asset{input, output}
	}
	skipDir := func(dir string) bool {
		for _, root := range excluded {
			if transform.IsPathDescendantOf(dir, root) {
				return true
			}
		}
		base := nodepath.Basename(dir)
		return base == "node_modules" || base == ".git"
	}
	readDirs := readahead.NewReadDirs(skipDir)
	defer readDirs.Close()
	var walkDir func(dir string)
	walkDir = func(dir string) {
		if skipDir(dir) {
			return
		}
		entries, readErr := readDirs.ReadDir(dir)
		if readErr != nil {
			return
		}
		for _, entry := range entries {
			child := nodepath.Join(dir, entry.Name())
			mode := entry.Type()
			if mode.IsDir() {
				walkDir(child)
			} else if mode&iofs.ModeSymlink != 0 {
				info, statErr := os.Stat(child)
				if statErr != nil {
					continue
				}
				if info.IsDir() {
					walkDir(child)
				} else {
					walkFile(child)
				}
			} else {
				walkFile(child)
			}
		}
	}
	for _, root := range getRootDirs(compilerOptions) {
		info, statErr := os.Stat(root)
		if statErr != nil {
			continue
		}
		if info.IsDir() {
			walkDir(root)
		} else {
			walkFile(root)
		}
	}

	// runtimes can be placed inside an output directory, including at its root
	if !isPackageProject(data) {
		for _, file := range getIncludeFiles(&data.ProjectOptions) {
			addOutput(file.output, "include:"+file.input)
		}
	}
	if pathTranslator.BuildInfoOutputPath != "" {
		outputs.files[buildInfoPath] = ""
		outputs.files[cachePath] = ""
		outputs.files[symbolsPath] = ""
	}
	if data.RojoConfigPath != "" {
		key := projectPathKey(fs, data.RojoConfigPath)
		if _, ok := outputs.files[key]; !ok {
			outputs.files[key] = ""
		}
	}
	return outputs, badName, err
}

func isPackageProject(data *transform.ProjectData) bool {
	return data.ProjectOptions.Type == transform.ProjectTypePackage || (data.ProjectOptions.Type == "" && data.IsPackage)
}

func syncProjectOutputs(fs vfs.FS, program *compiler.Program, outputs *projectOutputs, writeOnlyChanged bool) error {
	for _, a := range outputs.assets {
		if tspath.IsDeclarationFileName(a.input) {
			contents, err := transformDeclarationFile(program, a.input)
			if err != nil {
				return err
			}
			if writeOnlyChanged {
				if existing, err := os.ReadFile(a.output); err == nil && string(existing) == contents {
					continue
				}
			}
			if err := outputFile(a.output, []byte(contents)); err != nil {
				return err
			}
			continue
		}
		contents, err := os.ReadFile(a.input)
		if err != nil {
			return err
		}
		if writeOnlyChanged {
			if existing, err := os.ReadFile(a.output); err == nil && string(existing) == string(contents) {
				continue
			}
		}
		if err := outputFile(a.output, contents); err != nil {
			return err
		}
	}

	var readDirs *readahead.ReadDirs
	var clean func(directory string) (empty bool, err error)
	clean = func(directory string) (bool, error) {
		entries, err := readDirs.ReadDir(directory)
		if err != nil {
			return false, nil
		}
		remaining := 0
		for _, entry := range entries {
			if entry.Name() == ".git" {
				remaining++
				continue
			}
			output := nodepath.Join(directory, entry.Name())
			if entry.IsDir() {
				childEmpty, err := clean(output)
				if err != nil {
					return false, err
				}
				if childEmpty {
					if err := os.Remove(output); err != nil {
						return false, err
					}
				} else {
					remaining++
				}
			} else if _, ok := outputs.files[projectPathKey(fs, output)]; !ok {
				if err := os.RemoveAll(output); err != nil {
					return false, err
				}
			} else {
				remaining++
			}
		}
		return remaining == 0, nil
	}
	for _, root := range outputs.roots {
		// the outputs are written: only this walk changes the folders now, and only ones it has read. One
		// read-ahead per root, since a root can be inside another that was just cleaned.
		readDirs = readahead.NewReadDirs(func(directory string) bool { return nodepath.Basename(directory) == ".git" })
		_, err := clean(root)
		readDirs.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// Build is `rbxtsc build` for one project. It returns an error for the failures roblox-ts reports as a
// LoggableError (CLIError, ProjectError); everything else is in the result's diagnostics.
func Build(ctx context.Context, opts BuildOptions) (*EmitResult, error) {
	if opts.Incremental != nil {
		// the last build's save reads its program, which shares parsed files with this one
		opts.Incremental.WaitForSave()
	}
	fs := opts.FS
	if fs == nil {
		fs = DefaultFS()
	}
	cwd := opts.CurrentDirectory
	if cwd == "" {
		cwd = tspath.NormalizePath(mustGetwd())
	}
	projectPath := opts.Project
	if projectPath == "" {
		projectPath = "."
	}
	opts.Watch.reset()
	defer opts.Watch.finish(fs)
	tsConfigPath, err := findTsConfigPath(fs, cwd, projectPath, opts.Watch)
	if err != nil {
		return nil, err
	}
	// createProjectData's package.json and incrementalKey's, which a failed build may not get to
	opts.Watch.addPackageFiles(nodepath.Dirname(tsConfigPath))
	opts.Watch.addFile(nodepath.Join(nodepath.Dirname(tsConfigPath), "typetorch.json"))

	graphLoaded := false
	result, err := build(ctx, fs, cwd, tsConfigPath, opts, &graphLoaded)
	if diagnosticError, ok := errors.AsType[*diagnostics.DiagnosticError](err); ok {
		return &EmitResult{EmitSkipped: true, Fatal: !graphLoaded, Diagnostics: diagnosticError.Diagnostics}, nil
	}
	if err != nil {
		return nil, err
	}
	result.Diagnostics = compiler.SortAndDeduplicateDiagnostics(result.Diagnostics)
	result.EmitSkipped = hasErrors(result.Diagnostics)
	return result, nil
}

// build sets graphLoaded where ProjectBuild's constructor ends and ProjectBuild.build starts: only the latter
// catches a DiagnosticError.
func build(ctx context.Context, fs vfs.FS, cwd string, tsConfigPath string, opts BuildOptions, graphLoaded *bool) (result *EmitResult, err error) {
	defer func() {
		// ProjectError and DiagnosticError thrown from deep inside the transform helpers
		if r := recover(); r != nil {
			switch e := r.(type) {
			case *diagnostics.ProjectError:
				err = e
			case *diagnostics.DiagnosticError:
				err = e
			default:
				panic(r)
			}
		}
	}()

	// roblox-ts does not time this; goblox does (reported once --verbose is known), since watch rebuilds pay it every time
	setupStart := time.Now()
	loaded, errs := loadConfig(LoadOptions{
		Project:          tsConfigPath,
		CurrentDirectory: cwd,
		FS:               fs,
		Checkers:         opts.Checkers,
		SingleThreaded:   opts.SingleThreaded,
	})
	if loaded != nil {
		// also with errors, so fixing an extended config rebuilds
		for _, extended := range loaded.config.ExtendedSourceFiles() {
			opts.Watch.addFile(extended)
		}
		addWatchedSources(opts.Watch, loaded.config.CompilerOptions())
	}
	if len(errs) > 0 {
		return nil, &diagnostics.DiagnosticError{Diagnostics: errs}
	}

	// parseProjectConfig: raw.rbxts
	ownOptions, err := readProjectOptions(loaded.host, tsConfigPath, map[string]PartialProjectOptions{})
	if err != nil {
		return nil, err
	}
	projectOptions := transform.DEFAULT_PROJECT_OPTIONS
	ApplyProjectOptions(&projectOptions, ownOptions)
	ApplyProjectOptions(&projectOptions, opts.Overrides)
	// options of a referenced project: `{ ...DEFAULT_PROJECT_OPTIONS, ...inheritedOptions, ...config.raw.rbxts, ...referenceOverrides }`
	referenceOptions := func(own PartialProjectOptions) transform.ProjectOptions {
		options := transform.DEFAULT_PROJECT_OPTIONS
		ApplyProjectOptions(&options, ownOptions)
		ApplyProjectOptions(&options, own)
		ApplyProjectOptions(&options, opts.Overrides)
		return options
	}
	LogService.Verbose = projectOptions.Verbose

	data, err := createProjectData(fs, tsConfigPath, projectOptions)
	if err != nil {
		return nil, err
	}
	if !isPackageProject(data) {
		opts.Watch.addIgnored(data.ProjectOptions.IncludePath)
	}
	if data.RojoConfigPath != "" {
		opts.Watch.addFile(data.RojoConfigPath)
	} else {
		// the project file FindRojoConfigFilePath looks for first
		opts.Watch.addFile(nodepath.Join(data.ProjectPath, rojoDefaultProjectName))
	}

	// getParsedCommandLine
	compilerOptions := loaded.config.CompilerOptions()
	if compilerOptions.Composite.IsTrue() && compilerOptions.RootDir == "" {
		// composite projects default to the config directory, rather than the common source directory
		compilerOptions.RootDir = nodepath.Dirname(data.TsConfigPath)
		opts.Watch.addDir(compilerOptions.RootDir)
	}
	if validateCompilerOptionsErr := validateCompilerOptions(fs, compilerOptions, data.ProjectPath); validateCompilerOptionsErr != nil {
		return nil, validateCompilerOptionsErr
	}

	configPaths := map[string]bool{projectPathKey(fs, tsConfigPath): true}
	for _, extended := range loaded.config.ExtendedSourceFiles() {
		configPaths[projectPathKey(fs, extended)] = true
	}

	data.ProjectReferencePaths, err = mapReferencePaths(fs, cwd, loaded.config, referenceOptions, opts.Watch)
	if err != nil {
		return nil, err
	}

	// ProjectGraph.refreshRojoProjects
	if data.RojoConfigPath != "" {
		walkFS := rojoWalkFS(fs)
		rojoCheckFS := cachedvfs.From(walkFS)
		checkRojoProjectErr := checkRojoProject(rojoCheckFS, data.RojoConfigPath)
		walkFS.Close()
		rojoCheckFS.DisableAndClearCache()
		if checkRojoProjectErr != nil {
			return nil, checkRojoProjectErr
		}
	}
	*graphLoaded = true

	LogService.WriteLineIfVerbose("Building project: " + data.TsConfigPath)
	if LogService.Verbose {
		LogService.Write("parse tsconfig and project data")
		benchmarkEnd(setupStart)
	}
	if upToDate, ok, upToDateErr := tryUpToDate(ctx, fs, loaded, data, configPaths, opts); ok {
		return upToDate, upToDateErr
	}
	var program *compiler.Program
	benchmarkIfVerbose("create program", func() {
		// the checkers bind the files when they need them: a build with nothing to compile never does
		program = loaded.newProgramWithCache(opts.SourceFileCache, opts.VerifySourceFiles, true)
	})
	if opts.Watch != nil {
		// files the include patterns or imports pull in from outside rootDir, such as a typings folder
		for _, sourceFile := range program.GetSourceFiles() {
			if !program.IsSourceFileFromExternalLibrary(sourceFile) && !isNodeModulesPath(sourceFile.FileName()) {
				opts.Watch.addFile(sourceFile.FileName())
			}
		}
	}
	pathTranslator := createPathTranslator(loaded.config, data.ProjectOptions.Luau)
	if validateProjectOutputsErr := validateProjectOutputs(pathTranslator, program.Options()); validateProjectOutputsErr != nil {
		return nil, validateProjectOutputsErr
	}

	benchmarkIfVerbose("copy include files", func() { err = copyInclude(data) })
	if err != nil {
		return nil, err
	}

	var outputs *projectOutputs
	benchmarkIfVerbose("collect project outputs", func() {
		outputs, err = getProjectOutputs(fs, program, data, pathTranslator, configPaths)
	})
	if err != nil {
		return nil, err
	}

	var sourceFiles []*ast.SourceFile
	for _, sourceFile := range program.GetSourceFiles() {
		if program.SourceFileMayBeEmitted(sourceFile, false) && !sourceFile.IsDeclarationFile && !isJsonSourceFile(sourceFile) {
			sourceFiles = append(sourceFiles, sourceFile)
		}
	}

	var inc *incrementalBuild
	if incrementalEligible(opts, data, program.Options()) {
		benchmarkIfVerbose("compare with the last build", func() {
			inc = opts.Incremental.begin(fs, loaded, data, pathTranslator, program, sourceFiles, outputs)
		})
	}

	// compileFiles checks the rebound plugin output, which can differ from the original TypeScript
	keepGoing := opts.KeepGoing || opts.EmitFirst
	result = compileFiles(ctx, fs, program, data, pathTranslator, sourceFiles, keepGoing, inc)
	for _, rojoConfigFile := range result.rojoConfigFiles {
		if !isNodeModulesPath(rojoConfigFile) {
			opts.Watch.addFile(rojoConfigFile)
		}
	}
	if !result.EmitSkipped || keepGoing {
		benchmarkIfVerbose("copy non-compiled files", func() {
			err = syncProjectOutputs(fs, program, outputs, data.ProjectOptions.WriteOnlyChanged || inc != nil)
		})
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func isJsonSourceFile(sourceFile *ast.SourceFile) bool {
	return sourceFile.ScriptKind == core.ScriptKindJSON || strings.EqualFold(filepath.Ext(sourceFile.FileName()), ".json")
}
