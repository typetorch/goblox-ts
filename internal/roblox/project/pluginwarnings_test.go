package project

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/checker"
	"github.com/microsoft/typescript-go/internal/core"
	tsdiagnostics "github.com/microsoft/typescript-go/internal/diagnostics"
	"github.com/microsoft/typescript-go/internal/scanner"
)

// warnTestPlugin warns about the argument of `warnIf(x)` when its type is a function type, so the warning depends
// on types declared in other files. `warnAt(x)` warns at the declaration of x, which is in another file.
type warnTestPlugin struct{}

func (warnTestPlugin) Name() string { return "warn-test" }

func (warnTestPlugin) TransformSourceFile(ctx *TransformContext, file *ast.SourceFile) *ast.SourceFile {
	warn := func(at *ast.Node, message string) {
		sourceFile := ast.GetSourceFileOfNode(at)
		start := scanner.SkipTrivia(sourceFile.Text(), at.Pos())
		d := ast.NewDiagnosticFromSerialized(sourceFile, core.NewTextRange(start, at.End()), 0, tsdiagnostics.CategoryWarning, "", nil, nil, nil, false, false, false)
		ctx.AddDiagnostic(d.SetExternalData("warn-test", message))
	}
	var visit func(node *ast.Node) bool
	visit = func(node *ast.Node) bool {
		if node.Kind == ast.KindCallExpression {
			call := node.AsCallExpression()
			if symbol := ctx.Checker.GetSymbolAtLocation(call.Expression); symbol != nil && len(call.Arguments.Nodes) == 1 {
				argument := call.Arguments.Nodes[0]
				switch symbol.Name {
				case "warnIf":
					if len(ctx.Checker.GetSignaturesOfType(ctx.Checker.GetTypeAtLocation(argument), checker.SignatureKindCall)) > 0 {
						warn(argument, "a callback can't be sent")
					}
				case "warnAt":
					if target := ctx.Checker.GetSymbolAtLocation(argument); target != nil && len(checker.SkipAlias(target, ctx.Checker).Declarations) > 0 {
						target = checker.SkipAlias(target, ctx.Checker)
						warn(target.Declarations[0], "declared here")
					}
				}
			}
		}
		node.ForEachChild(visit)
		return false
	}
	file.AsNode().ForEachChild(visit)
	return file
}

var registerWarnTest = sync.OnceFunc(func() {
	RegisterPlugin("warn-test", func(map[string]any) (Plugin, error) { return warnTestPlugin{}, nil })
})

// rbxtsForTests is @rbxts of the oracle's test project, or skips the test.
func rbxtsForTests(t *testing.T) string {
	t.Helper()
	oracle := os.Getenv("GOBLOX_ORACLE")
	if oracle == "" {
		oracle = defaultOracle
	}
	rbxts := filepath.Join(oracle, "tests", "node_modules", "@rbxts")
	if _, err := os.Stat(filepath.Join(rbxts, "compiler-types")); err != nil {
		t.Skipf("no @rbxts/compiler-types in the oracle (set GOBLOX_ORACLE): %v", err)
	}
	return rbxts
}

// warningsIn counts the warnings of result in fileName.
func warningsIn(result *EmitResult, fileName string) int {
	count := 0
	for _, d := range result.Diagnostics {
		if d.Category() == tsdiagnostics.CategoryWarning && d.File() != nil && strings.HasSuffix(d.File().FileName(), fileName) {
			count++
		}
	}
	return count
}

func (f *incrementalFixture) wantWarnings(step string, result *EmitResult, fileName string, want int) {
	f.t.Helper()
	if got := warningsIn(result, fileName); got != want {
		f.t.Errorf("%s: %d warnings in %s, want %d: %v", step, got, fileName, want, diagnosticLines(result.Diagnostics))
	}
}

// committed checks whether the last build saved its state: a build that saves none leaves the next one to compile
// what it compiled.
func (f *incrementalFixture) committed(step string) {
	f.t.Helper()
	f.check(step + ", built again")
	f.compiled(step+", built again", 0)
}

func TestIncrementalPluginWarnings(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	rbxts := rbxtsForTests(t)
	registerLiteralDouble()
	registerWarnTest()
	for _, persist := range []bool{false, true} { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
		t.Run(fmt.Sprintf("persist=%v", persist), func(t *testing.T) {
			runPluginWarnings(t, rbxts, persist)
		})
	}
}

func runPluginWarnings(t *testing.T, rbxts string, persist bool) {
	f := newIncrementalFixture(t, rbxts, true, persist, false)
	dir := f.dir
	editTestFile(t, dir, "tsconfig.json", `"plugins": [{ "transform": "literal-double" }]`, `"plugins": [{ "transform": "warn-test" }, { "transform": "literal-double" }]`)
	editTestFile(t, dir, "src/shared/globals.d.ts", "declare function double", "declare function warnIf(value: unknown): void;\ndeclare function warnAt(value: unknown): void;\ndeclare function double")
	writeTestFile(t, dir, "src/shared/config.ts", "export type Setting = () => void;\nexport const DEFAULT = 1;\n")
	writeTestFile(t, dir, "src/client/warned.ts", "import { DEFAULT, Setting } from \"shared/config\";\nprint(DEFAULT);\n"+
		"export function use(setting: Setting) {\n\twarnIf(setting);\n}\n")
	fast := persist

	result := f.check("cold")
	total := f.session.lastCompiled
	f.wantWarnings("cold", result, "client/warned.ts", 1)

	result = f.check("no change")
	f.wantWarnings("no change", result, "client/warned.ts", 1)
	f.compiled("no change", 0)
	f.withoutProgram("no change", fast)
	result = f.check("no change again")
	f.wantWarnings("no change again", result, "client/warned.ts", 1)
	f.withoutProgram("no change again", fast)

	editTestFile(t, dir, "src/client/quiet.ts", "QUIET = 1", "QUIET = 2")
	result = f.check("edit elsewhere")
	f.wantWarnings("edit elsewhere", result, "client/warned.ts", 1)
	f.compiled("edit elsewhere", 1)
	f.committed("edit elsewhere")

	editTestFile(t, dir, "src/client/warned.ts", "export function use", "// moves the warning\nexport function use")
	result = f.check("edit of the warning's file")
	f.wantWarnings("edit of the warning's file", result, "client/warned.ts", 1)
	f.compiled("edit of the warning's file", 1)
	f.committed("edit of the warning's file")

	editTestFile(t, dir, "src/shared/config.ts", "Setting = () => void", "Setting = number")
	result = f.check("edit of the type the warning depends on")
	f.wantWarnings("edit of the type the warning depends on", result, "client/warned.ts", 0)
	f.committed("edit of the type the warning depends on")
	editTestFile(t, dir, "src/shared/config.ts", "Setting = number", "Setting = () => void")
	result = f.check("type the warning depends on, back")
	f.wantWarnings("type the warning depends on, back", result, "client/warned.ts", 1)
	f.committed("type the warning depends on, back")

	writeTestFile(t, dir, "src/server/second.ts", "export function cb(callback: () => void) {\n\twarnIf(callback);\n}\n")
	result = f.check("second warning added")
	f.wantWarnings("second warning added", result, "client/warned.ts", 1)
	f.wantWarnings("second warning added", result, "server/second.ts", 1)
	f.compiled("second warning added", 1)
	result = f.check("second warning, no change")
	f.wantWarnings("second warning, no change", result, "client/warned.ts", 1)
	f.wantWarnings("second warning, no change", result, "server/second.ts", 1)
	f.compiled("second warning, no change", 0)
	f.withoutProgram("second warning, no change", fast)

	editTestFile(t, dir, "src/client/warned.ts", "\twarnIf(setting);\n", "\tsetting();\n")
	result = f.check("warning fixed")
	f.wantWarnings("warning fixed", result, "client/warned.ts", 0)
	f.wantWarnings("warning fixed", result, "server/second.ts", 1)
	f.committed("warning fixed")
	if err := os.Remove(filepath.Join(dir, "src/server/second.ts")); err != nil {
		t.Fatal(err)
	}
	result = f.check("file with a warning deleted")
	if len(result.Diagnostics) != 0 {
		t.Errorf("file with a warning deleted: %v", diagnosticLines(result.Diagnostics))
	}
	f.committed("file with a warning deleted")

	// a warning in another file than the one the plugins ran on: every build runs them on every file
	editTestFile(t, dir, "src/client/warned.ts", "\tsetting();\n", "\tsetting();\n\twarnAt(DEFAULT);\n")
	result = f.check("warning in another file")
	f.wantWarnings("warning in another file", result, "shared/config.ts", 1)
	result = f.check("warning in another file, built again")
	f.wantWarnings("warning in another file, built again", result, "shared/config.ts", 1)
	if f.session.lastCompiled == 0 {
		t.Errorf("warning in another file, built again: saved a state")
	}
	editTestFile(t, dir, "src/client/warned.ts", "\twarnAt(DEFAULT);\n", "\twarnIf(setting);\n")
	result = f.check("back to a warning in its file")
	f.wantWarnings("back to a warning in its file", result, "client/warned.ts", 1)
	f.wantWarnings("back to a warning in its file", result, "shared/config.ts", 0)
	f.committed("back to a warning in its file")

	if persist {
		// a new process (or a restarted `goblox -w`) reads the warnings from the cache file
		f.session = &IncrementalSession{Persist: true}
		result = f.check("restart")
		f.wantWarnings("restart", result, "client/warned.ts", 1)
		f.compiled("restart", 0)
		f.session = &IncrementalSession{Persist: true}
		editTestFile(t, dir, "src/client/quiet.ts", "QUIET = 2", "QUIET = 3")
		result = f.check("restart, edit elsewhere")
		f.wantWarnings("restart, edit elsewhere", result, "client/warned.ts", 1)
		f.compiled("restart, edit elsewhere", 1)

		cachePath := filepath.Join(dir, "out", "tsconfig.goblox.tsbuildinfo")
		good := readTestFile(t, dir, "out/tsconfig.goblox.tsbuildinfo")
		if !strings.Contains(good, `"warnings"`) {
			t.Errorf("the cache file has no warnings")
		}
		for name, text := range map[string]string{
			"truncated": good[:len(good)/2],
			"old":       "goblox-incremental-0\n" + good[len(incrementalCacheMagic):],
			// a cache without the warnings, as no build that had them wrote it: a full build
			"corrupt warnings": strings.Replace(good, `"warnings"`, `"warningz"`, 1),
		} {
			if err := os.WriteFile(cachePath, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			result = f.check("cache: " + name)
			f.wantWarnings("cache: "+name, result, "client/warned.ts", 1)
			if f.session.lastCompiled != total {
				t.Errorf("cache %s: compiled %d files, want a full build of %d", name, f.session.lastCompiled, total)
			}
			result = f.check("cache: " + name + ", built again")
			f.wantWarnings("cache: "+name+", built again", result, "client/warned.ts", 1)
			f.compiled("cache: "+name+", built again", 0)
		}
	}
}

// A diagnostic of the compile in a file the plugins didn't print: the build prints that file and compiles the same
// files again, and saves its state when the diagnostic is a warning.
func TestIncrementalDiagnosticsInUnprintedFiles(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	rbxts := rbxtsForTests(t)
	registerLiteralDouble()
	for _, c := range []struct{ persist, many bool }{{false, false}, {true, false}, {true, true}} { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
		t.Run(fmt.Sprintf("persist=%v,many=%v", c.persist, c.many), func(t *testing.T) {
			runDiagnosticsInUnprintedFiles(t, rbxts, c.persist, c.many)
		})
	}
}

// many adds files, so a one-shot build that compiles them all drops the replaced ASTs of its program (compileFiles
// then needs a new program to print a file).
func runDiagnosticsInUnprintedFiles(t *testing.T, rbxts string, persist bool, many bool) {
	f := newIncrementalFixture(t, rbxts, true, persist, false)
	dir := f.dir
	if many {
		for i := range 160 {
			writeTestFile(t, dir, fmt.Sprintf("src/shared/many/m%d.ts", i), fmt.Sprintf("export const M%d = double(%d);\n", i, i))
		}
	}
	editTestFile(t, dir, "default.project.json", `"ServerScriptService":`, `"ReplicatedFirst": { "$className": "ReplicatedFirst", "first": { "$path": "out/first" } },
		"ServerScriptService":`)
	// an import calls the runtime library
	writeTestFile(t, dir, "src/first/boot.client.ts", "import { PORT } from \"shared/net\";\nprint(PORT);\n")

	result := f.check("cold")
	total := f.session.lastCompiled
	f.wantWarnings("cold", result, "first/boot.client.ts", 1)

	result = f.check("no change")
	f.wantWarnings("no change", result, "first/boot.client.ts", 1)
	// the file with the warning is compiled each time
	f.compiled("no change", 1)
	result = f.check("no change again")
	f.wantWarnings("no change again", result, "first/boot.client.ts", 1)
	f.compiled("no change again", 1)

	editTestFile(t, dir, "src/client/leaf.ts", "export const LEAF", "// a comment\nexport const LEAF")
	result = f.check("edit elsewhere")
	f.wantWarnings("edit elsewhere", result, "first/boot.client.ts", 1)
	f.compiled("edit elsewhere", 2)

	editTestFile(t, dir, "src/first/boot.client.ts", "print(PORT);", "// moves the warning\nprint(PORT);")
	result = f.check("edit of the warning's file")
	f.wantWarnings("edit of the warning's file", result, "first/boot.client.ts", 1)
	f.compiled("edit of the warning's file", 1)

	// a second file with the warning, not yet printed
	writeTestFile(t, dir, "src/first/second.client.ts", "import { TYPED_PORT } from \"shared/net\";\nprint(TYPED_PORT);\n")
	result = f.check("second warning")
	f.wantWarnings("second warning", result, "first/boot.client.ts", 1)
	f.wantWarnings("second warning", result, "first/second.client.ts", 1)
	if f.session.lastCompiled >= total {
		t.Errorf("second warning: compiled %d files, a full build is %d", f.session.lastCompiled, total)
	}
	f.check("second warning, built again")
	f.compiled("second warning, built again", 2)

	editTestFile(t, dir, "src/first/boot.client.ts", "import { PORT } from \"shared/net\";\n", "const PORT = 1;\n")
	result = f.check("warning fixed")
	f.wantWarnings("warning fixed", result, "first/boot.client.ts", 0)
	f.wantWarnings("warning fixed", result, "first/second.client.ts", 1)

	// an error of the compile in a file the plugins didn't print writes and saves nothing, until it's fixed
	editTestFile(t, dir, "src/client/quiet.ts", "export const QUIET = 1;", "export const QUIET = 1;\nexport const SAME = QUIET == (2 as number);")
	result = f.check("roblox-ts error")
	f.wantErrorIn("roblox-ts error", result, "client/quiet.ts")
	if f.session.lastCompiled >= total {
		t.Errorf("roblox-ts error: compiled %d files, a full build is %d", f.session.lastCompiled, total)
	}
	result = f.check("roblox-ts error, built again")
	f.wantErrorIn("roblox-ts error, built again", result, "client/quiet.ts")
	editTestFile(t, dir, "src/client/quiet.ts", "QUIET == (2 as number)", "QUIET === (2 as number)")
	result = f.check("roblox-ts error fixed")
	if hasErrors(result.Diagnostics) {
		t.Errorf("roblox-ts error fixed: %v", diagnosticLines(result.Diagnostics))
	}
	f.wantWarnings("roblox-ts error fixed", result, "first/second.client.ts", 1)
}
