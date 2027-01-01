// Command goblox is the goblox-ts CLI: a port of the roblox-ts compiler (TypeScript -> Luau) on top of
// typescript-go. It is a drop-in for `rbxtsc` (see docs/goblox/CLI.md).
//
//	goblox [build] [flags]   build a project, like `rbxtsc build`
//	goblox watch [flags]     goblox build -w
//	goblox check [flags]     type check only, with timings (the Phase 0 benchmark)
//	goblox --version         goblox 0.1.0 (roblox-ts 3.0.0 compatible, typescript 7.x)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"time"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/core"
	tsdiagnostics "github.com/microsoft/typescript-go/internal/diagnostics"
	"github.com/microsoft/typescript-go/internal/diagnosticwriter"
	"github.com/microsoft/typescript-go/internal/roblox/diagnostics"
	"github.com/microsoft/typescript-go/internal/roblox/project"
	"github.com/microsoft/typescript-go/internal/roblox/transform"
	"github.com/microsoft/typescript-go/internal/tspath"
)

// version is goblox's own version. Release builds set it with -ldflags "-X main.version=<npm version>".
var version = "0.1.0"

// ROBLOX_TS_VERSION is the roblox-ts release whose output goblox reproduces.
const ROBLOX_TS_VERSION = "3.0.0"

func versionString() string {
	return fmt.Sprintf("goblox %s (roblox-ts %s compatible, typescript %s)", version, ROBLOX_TS_VERSION, core.Version())
}

func main() {
	transform.GOBLOX_VERSION = version
	project.TuneGC()
	args := os.Args[1:]
	// yargs' .version(): -v/--version wins over everything else, with any command
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "-v" || arg == "--version" || arg == "-version" {
			fmt.Println(versionString())
			os.Exit(0)
		}
	}
	if len(args) > 0 {
		switch args[0] {
		case "check":
			os.Exit(runCheck(args[1:]))
		case "build":
			args = args[1:]
		case "watch":
			args = append([]string{"-watch"}, args[1:]...)
		}
	}
	os.Exit(runBuild(args))
}

// buildFlags are CLI/commands/build.ts's options. Go's flag package takes -name and --name alike.
type buildFlags struct {
	set         *flag.FlagSet
	projectPath *string
	checkers    *int
	timing      *bool
	cpuProfile  *string
	memProfile  *string
	// noIncremental compiles every file, without the cache and without watch mode's state
	noIncremental *bool
	emitFirst     *bool
	noHandoff     *bool
	lowMemory     *bool
	// hibernateAfter is how long a watcher idles before it drops its in-memory state
	hibernateAfter *time.Duration
}

func newBuildFlags() *buildFlags {
	flags := flag.NewFlagSet("goblox", flag.ContinueOnError)
	f := &buildFlags{set: flags}
	f.projectPath = flags.String("project", ".", "project path")
	flags.StringVar(f.projectPath, "p", ".", "project path (alias of --project)")
	flags.Bool("watch", false, "enable watch mode")
	flags.Bool("w", false, "enable watch mode (alias of --watch)")
	flags.Bool("usePolling", false, "use polling for watch mode, without the OS's change events")
	flags.Bool("verbose", false, "enable verbose logs")
	flags.Bool("noInclude", false, "do not copy include files")
	flags.Bool("logTruthyChanges", false, "logs changes to truthiness evaluation from Lua truthiness rules")
	flags.Bool("logTruncatedPaths", false, "accepted for compatibility; goblox never truncates paths")
	flags.Bool("writeOnlyChanged", false, "only write output files whose contents changed (on by default in watch mode)")
	flags.Bool("writeTransformedFiles", false, "writes resulting TypeScript ASTs after transformers to out directory")
	flags.Bool("optimizedLoops", false, "optimize simple loops")
	flags.String("type", "", `override project type ("game", "model" or "package")`)
	includePath := flags.String("includePath", "", "folder to copy runtime files to")
	flags.StringVar(includePath, "i", "", "folder to copy runtime files to (alias of --includePath)")
	flags.String("rojo", "", "manually select Rojo project file")
	flags.Bool("allowCommentDirectives", false, "allow @ts-ignore and similar comment directives")
	flags.Bool("luau", false, "emit files with .luau extension")
	flags.Bool("stripComments", false, "leave comments out of the output, except the compiler header and //! directives (goblox only)")
	f.checkers = flags.Int("checkers", 0, "number of type checkers (0 = min(4, physical cores), 4 with 8+ threads)")
	f.timing = flags.Bool("timing", false, "print the build time")
	f.cpuProfile = flags.String("cpuprofile", "", "write a Go CPU profile to this file (goblox only)")
	f.memProfile = flags.String("memprofile", "", "write a Go heap profile to this file at exit (goblox only)")
	f.noIncremental = flags.Bool("noIncremental", false, "compile every file, ignoring what the last build left (goblox only)")
	f.emitFirst = flags.Bool("emitFirst", false, "in watch mode, write the files without errors and report the errors after (goblox only)")
	f.hibernateAfter = flags.Duration("hibernateAfter", time.Hour, "watch mode: after this long without a build, drop the in-memory state until the next change, 0 = never (goblox only)")
	f.noHandoff = flags.Bool("noHandoff", false, "build in this process, even when a `goblox -w` of the project could build it (goblox only)")
	f.lowMemory = flags.Bool("lowMemory", false, "lower peak memory via wave checker recycling, AST eviction and GOGC 50, at higher wall time; peak memory still scales with the project, about 270 MB for a 400-file game (goblox only)")
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(), "%s\n\nUsage: goblox [build|watch] [flags]\n       goblox check [flags]\n\nFlags:\n", versionString())
		flags.PrintDefaults()
	}
	return f
}

// runBuild is CLI/commands/build.ts.
func runBuild(args []string) int {
	f := newBuildFlags()
	flags := f.set
	// yargs' .fail() and .help() print to stdout; Go's flag package would print to stderr
	flags.SetOutput(io.Discard)
	normalized, failure := normalizeArgs(flags, args)
	if failure == "" {
		if err := flags.Parse(normalized); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				flags.SetOutput(os.Stdout)
				flags.Usage()
				return 0
			}
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		failure = validateArgs(flags)
	}
	if failure != "" {
		// LogService.fatal, exit code 1 and not Go's 2
		fmt.Println(failure)
		return 1
	}

	if *f.cpuProfile != "" {
		out, err := os.Create(*f.cpuProfile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := pprof.StartCPUProfile(out); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer func() {
			pprof.StopCPUProfile()
			out.Close()
		}()
	}
	if *f.memProfile != "" {
		defer func() {
			out, err := os.Create(*f.memProfile)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return
			}
			defer out.Close()
			runtime.GC()
			if err := pprof.Lookup("allocs").WriteTo(out, 0); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		}()
	}

	start := time.Now()
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cwd = tspath.NormalizePath(cwd)
	fs := project.DefaultFS()

	// DO NOT PROVIDE DEFAULTS, USE DEFAULT_PROJECT_OPTIONS: only the flags that were given override
	overrides := project.PartialProjectOptions{}
	watch := false
	flags.Visit(func(f *flag.Flag) {
		getter := f.Value.(flag.Getter)
		switch f.Name {
		case "project", "p", "checkers", "timing", "cpuprofile", "memprofile", "logTruncatedPaths", "usePolling", "noIncremental", "emitFirst", "noHandoff", "lowMemory", "hibernateAfter":
			return
		case "w", "watch":
			watch = getter.Get().(bool)
		case "i":
			overrides["includePath"] = nodePathResolve(cwd, getter.Get().(string))
		case "includePath", "rojo":
			overrides[f.Name] = nodePathResolve(cwd, getter.Get().(string))
		default:
			overrides[f.Name] = getter.Get()
		}
	})

	lowMemory := *f.lowMemory || os.Getenv("GOBLOX_LOW_MEMORY") == "1"
	checkers := *f.checkers
	if lowMemory {
		_ = os.Setenv("GOBLOX_LOW_MEMORY", "1")
		project.TuneLowMemoryGC()
		if checkers == 0 {
			checkers = 1
		}
	}

	opts := project.BuildOptions{
		EmitFirst:        *f.emitFirst,
		Project:          *f.projectPath,
		CurrentDirectory: cwd,
		FS:               fs,
		Overrides:        overrides,
		Checkers:         checkers,
	}
	if !*f.noIncremental {
		opts.Incremental = &project.IncrementalSession{Persist: true}
	}
	if watch {
		return runWatch(opts, newHandoffServer(opts, *f.noHandoff || handoffDisabledByEnv()), *f.hibernateAfter, flags.Lookup("usePolling").Value.(flag.Getter).Get().(bool))
	}

	// a running `goblox -w` of the project builds it with what it already parsed, when it can build it
	// exactly as this process would
	code, handedOff := 0, false
	if *f.cpuProfile == "" && *f.memProfile == "" && !*f.noHandoff && !handoffDisabledByEnv() {
		code, handedOff = handOff(opts, stdOutput)
	}
	if !handedOff {
		code = buildExitCode(buildOnce(opts, stdOutput))
	}
	if *f.timing {
		fmt.Fprintf(os.Stderr, "Build time: %v\n", time.Since(start).Round(time.Millisecond))
	}
	return code
}

// consoleOutput is where a build reports: the process's stdout and stderr, or the client of a handed-off
// build.
type consoleOutput struct {
	stdout io.Writer
	stderr io.Writer
}

var stdOutput = consoleOutput{stdout: os.Stdout, stderr: os.Stderr}

// buildExitCode is the exit code of a build that buildOnce returned.
func buildExitCode(_ *project.EmitResult, errorCount int, ok bool) int {
	if !ok || errorCount > 0 {
		return 1
	}
	return 0
}

// newLine is ts.sys.newLine.
var newLine = func() string {
	if runtime.GOOS == "windows" {
		return "\r\n"
	}
	return "\n"
}()

func formattingOptions(cwd string, useCaseSensitiveFileNames bool) *diagnosticwriter.FormattingOptions {
	return &diagnosticwriter.FormattingOptions{
		NewLine: newLine,
		ComparePathsOptions: tspath.ComparePathsOptions{
			CurrentDirectory:          cwd,
			UseCaseSensitiveFileNames: useCaseSensitiveFileNames,
		},
	}
}

// newReporter is ts.createDiagnosticReporter(ts.sys, true).
func newReporter(cwd string, useCaseSensitiveFileNames bool, out io.Writer) func([]*ast.Diagnostic) {
	formatOpts := formattingOptions(cwd, useCaseSensitiveFileNames)
	return func(diags []*ast.Diagnostic) {
		for _, d := range diags {
			diagnostics.WriteWithColorAndContext(out, d, formatOpts)
			fmt.Fprint(out, newLine)
		}
	}
}

// logDiagnostics is LoggableError.log(): LogService.writeLine(formatDiagnostics(diagnostics)).
func logDiagnostics(opts project.BuildOptions, diags []*ast.Diagnostic, out io.Writer) {
	formatOpts := formattingOptions(opts.CurrentDirectory, opts.FS.UseCaseSensitiveFileNames())
	for _, d := range diags {
		diagnostics.WriteWithColorAndContext(out, d, formatOpts)
	}
	fmt.Fprint(out, "\n")
}

// buildOnce runs one build and reports its diagnostics, and its panics on stderr. ok is false when the
// build failed before compiling (a CLIError, a ProjectError or an I/O error), which was reported as one
// error and is in err; errorCount counts error diagnostics.
func buildOnce(opts project.BuildOptions, out consoleOutput) (result *project.EmitResult, errorCount int, ok bool) {
	result, err := project.Build(context.Background(), opts)
	if err != nil {
		var projectError *diagnostics.ProjectError
		var cliError *project.CLIError
		switch {
		case errors.As(err, &projectError):
			logDiagnostics(opts, []*ast.Diagnostic{diagnostics.CreateTextDiagnostic(projectError.Message, tsdiagnostics.CategoryError)}, out.stdout)
		case errors.As(err, &cliError):
			logDiagnostics(opts, []*ast.Diagnostic{diagnostics.CreateTextDiagnostic(cliError.Message, tsdiagnostics.CategoryError)}, out.stdout)
		default:
			fmt.Fprintln(out.stderr, err)
		}
		return nil, 1, false
	}

	if result.Fatal {
		logDiagnostics(opts, result.Diagnostics, out.stdout)
	} else {
		newReporter(opts.CurrentDirectory, opts.FS.UseCaseSensitiveFileNames(), out.stdout)(result.Diagnostics)
	}
	if len(result.Panics) > 0 {
		files := make([]string, 0, len(result.Panics))
		for file := range result.Panics {
			files = append(files, file)
		}
		sort.Strings(files)
		for _, file := range files {
			fmt.Fprintf(out.stderr, "goblox: %s: %s\n", file, strings.TrimSpace(result.Panics[file]))
		}
	}
	for _, d := range result.Diagnostics {
		if d.Category() == tsdiagnostics.CategoryError {
			errorCount++
		}
	}
	return result, errorCount, true
}

func nodePathResolve(cwd, p string) string {
	if p == "" {
		return p
	}
	return tspath.GetNormalizedAbsolutePath(p, cwd)
}
