package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/microsoft/typescript-go/internal/roblox/project"
	"github.com/microsoft/typescript-go/internal/tspath"
)

// snippetCompilerTypes and snippetTypes are a tiny @rbxts/compiler-types and @rbxts/types, so these tests run
// without the real packages.
const snippetCompilerTypes = `
interface Array<T> { length: number; [n: number]: T; }
interface Boolean {}
interface CallableFunction {}
interface Function {}
interface IArguments {}
interface NewableFunction {}
interface Number {}
interface Object {}
interface RegExp {}
interface String {}
interface Promise<T> {}
`

const snippetTypes = `
declare function print(...params: Array<unknown>): void;
`

// snippetBuild is how a test builds and reports.
type snippetBuild struct {
	name string
	// incremental is the CLI's default (a cache file); without it the build is --noIncremental
	incremental bool
	// watch is the first build of `goblox -w`
	watch bool
	// env is set for the build
	env map[string]string
}

var snippetBuilds = []snippetBuild{
	{name: "noIncremental"},
	{name: "incremental", incremental: true},
	{name: "watch", incremental: true, watch: true},
}

// writeSnippetProject writes files below a new folder and returns it.
func writeSnippetProject(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if long, err := filepath.EvalSymlinks(dir); err == nil {
		dir = long
	}
	dir = filepath.ToSlash(dir)
	base := map[string]string{
		"package.json": `{ "name": "fixture" }`,
		"node_modules/@rbxts/compiler-types/package.json": `{ "name": "@rbxts/compiler-types", "types": "index.d.ts" }`,
		"node_modules/@rbxts/compiler-types/index.d.ts":   snippetCompilerTypes,
		"node_modules/@rbxts/types/package.json":          `{ "name": "@rbxts/types", "types": "index.d.ts" }`,
		"node_modules/@rbxts/types/index.d.ts":            snippetTypes,
	}
	for name, text := range base {
		writeWatchTestFile(t, filepath.Join(dir, filepath.FromSlash(name)), text)
	}
	for name, text := range files {
		writeWatchTestFile(t, filepath.Join(dir, filepath.FromSlash(name)), text)
	}
	return dir
}

// runSnippetBuild builds the project in dir like the CLI does and returns what it printed. A panic while
// reporting fails the test instead of the test binary.
func runSnippetBuild(t *testing.T, dir string, b snippetBuild, overrides project.PartialProjectOptions) (stdout string, stderr string) {
	t.Helper()
	for name, value := range b.env {
		t.Setenv(name, value)
	}
	if overrides == nil {
		overrides = project.PartialProjectOptions{}
	}
	opts := project.BuildOptions{
		Project:          dir,
		CurrentDirectory: tspath.NormalizePath(dir),
		FS:               project.DefaultFS(),
		Overrides:        overrides,
	}
	if b.incremental {
		opts.Incremental = &project.IncrementalSession{Persist: true}
	}
	var out, errOut bytes.Buffer
	console := consoleOutput{stdout: &out, stderr: &errOut}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("%s: panic: %v\nprinted so far:\n%s", b.name, r, out.String())
			}
		}()
		if b.watch {
			w := newWatchSession(opts)
			w.build(w.opts, console)
			opts = w.opts
		} else {
			buildOnce(opts, console)
		}
	}()
	if opts.Incremental != nil {
		opts.Incremental.WaitForSave()
	}
	return out.String(), errOut.String()
}

// TestCommentDirectiveSnippets checks the code snippet of diagnostics created with a text range (the
// comment directive error, which reports a span that runs past the directive like roblox-ts) and of the Rojo
// data error, which reports the whole source file, against what rbxtsc printed for the same projects.
// Before, a span that ran past the end of the file panicked in the diagnostic writer.
func TestCommentDirectiveSnippets(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	raw, err := os.ReadFile(filepath.Join("testdata", "directive_snippets.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Project  json.RawMessage `json:"project"`
		Tsconfig json.RawMessage `json:"tsconfig"`
		Cases    map[string]struct {
			Files  map[string]string `json:"files"`
			Rbxtsc string            `json:"rbxtsc"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("no cases")
	}
	for name, c := range fixture.Cases { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
		t.Run(name, func(t *testing.T) {
			// rbxtsc ran on Windows: its new line is \r\n and its paths use \
			want := strings.ReplaceAll(c.Rbxtsc, "\r\n", newLine)
			sep := string(filepath.Separator)
			want = strings.ReplaceAll(want, `out\unmapped\`, "out"+sep+"unmapped"+sep)
			for _, b := range snippetBuilds {
				files := map[string]string{
					"default.project.json": string(fixture.Project),
					"tsconfig.json":        string(fixture.Tsconfig),
				}
				for file, text := range c.Files {
					files[file] = text
				}
				dir := writeSnippetProject(t, files)
				got, stderr := runSnippetBuild(t, dir, b, nil)
				if got != want {
					t.Errorf("%s printed\n%q\nrbxtsc printed\n%q", b.name, got, want)
				}
				if stderr != "" {
					t.Errorf("%s stderr: %s", b.name, stderr)
				}
			}
		})
	}
}

const evictionProjectJSON = `{
	"name": "fixture",
	"tree": {
		"$className": "DataModel",
		"ReplicatedFirst": { "$className": "ReplicatedFirst", "first": { "$path": "out/first" } },
		"ReplicatedStorage": {
			"$className": "ReplicatedStorage",
			"include": { "$path": "include", "node_modules": { "$className": "Folder", "@rbxts": { "$path": "node_modules/@rbxts" } } },
			"shared": { "$path": "out/shared" }
		}
	}
}
`

const evictionTsconfig = `{
	"compilerOptions": {
		"allowSyntheticDefaultImports": true,
		"downlevelIteration": true,
		"module": "commonjs",
		"moduleResolution": "Node",
		"noLib": true,
		"moduleDetection": "force",
		"strict": true,
		"target": "ESNext",
		"typeRoots": ["node_modules/@rbxts"],
		"rootDir": "src",
		"outDir": "out",
		"incremental": true,
		"tsBuildInfoFile": "out/tsconfig.tsbuildinfo"
	},
	"include": ["src"]
}
`

// evictionFiles is a project large enough for --lowMemory's AST eviction (150 files or more) whose warnings
// sit in files spread over the build, at the places a code snippet can go wrong.
func evictionFiles(withError bool) map[string]string {
	files := map[string]string{
		"default.project.json": evictionProjectJSON,
		"tsconfig.json":        evictionTsconfig,
	}
	for i := range 170 {
		files[fmt.Sprintf("src/shared/f%03d.ts", i)] = fmt.Sprintf("export const v%d = %d;\n", i, i)
	}
	long := func(prefix string) string {
		var b strings.Builder
		for i := range 10 {
			fmt.Fprintf(&b, "export const %s%d = [\n\t1,\n\t2,\n];\n", prefix, i)
		}
		return b.String()
	}
	warnings := map[string]string{
		"first_line":       "const n = 0 as number; if (n) print(n);\nexport {};\n",
		"last_line":        "export const a = 1;\nconst n = 0 as number;\nif (n) print(n);",
		"crlf":             "export const a = 1;\r\nconst n = 0 as number;\r\nif (n) {\r\n\tprint(n);\r\n}\r\n",
		"crlf_last_line":   "export const a = 1;\r\nconst n = 0 as number;\r\nif (n) print(n);",
		"non_ascii":        "const s = \"héllo 日本 \U0001F600\";\nconst n = 0 as number;\nif (n) print(s, \"\U0001F600日本é\", n);\n",
		"past_middle":      long("p") + "const n = 0 as number;\nif (n) print(n);\n" + long("s"),
		"several":          "const n = 0 as number;\nconst m = 1 as number;\nif (n) print(n);\nif (m) print(m);\nwhile (n && m) print(\"é\");\nexport {};\n",
		"trailing_spaces":  "const n = 0 as number;   \nif (n) print(n);   \t\n",
		"empty":            "",
		"only_whitespace":  "\n\n   \n",
		"in_a_long_import": "import { v1 } from \"./f001\";\nimport { v2 } from \"./f002\";\nconst n = v1 as number;\nif (n) print(n, v2);\n",
	}
	i := 0
	for name, text := range warnings {
		// spread over the files, so they land in different waves
		files[fmt.Sprintf("src/shared/f%03d.ts", 7+i*15)] = text
		files[fmt.Sprintf("src/shared/w_%s.ts", name)] = text
		i++
	}
	// the runtime library in ReplicatedFirst, the warning that first crashed --lowMemory
	files["src/first/loading.client.ts"] = "import { v3 } from \"../shared/f003\";\nprint(v3);"
	files["src/first/crlf.client.ts"] = "import { v4 } from \"../shared/f004\";\r\nprint(\"é\U0001F600\", v4);\r\n"
	if withError {
		files["src/shared/f169.ts"] = "export const a = 1;\n// @ts-ignore\nconst e: number = 1;"
	}
	return files
}

// TestEvictionKeepsReportedText checks that AST eviction (--lowMemory, GOBLOX_CHECKER_WAVE) keeps the text of
// the files that reported diagnostics: what is printed matches a build without eviction exactly. Before, a
// warning in an evicted file panicked in the diagnostic writer.
func TestEvictionKeepsReportedText(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	noEviction := map[string]string{"GOBLOX_LOW_MEMORY": "", "GOBLOX_CHECKER_WAVE": "", "GOBLOX_EVICT_ASTS": ""}
	eviction := []snippetBuild{
		{name: "lowMemory", env: map[string]string{"GOBLOX_LOW_MEMORY": "1", "GOBLOX_CHECKER_WAVE": "", "GOBLOX_EVICT_ASTS": ""}},
		{name: "lowMemory/incremental", incremental: true, env: map[string]string{"GOBLOX_LOW_MEMORY": "1", "GOBLOX_CHECKER_WAVE": "", "GOBLOX_EVICT_ASTS": ""}},
		{name: "wave10", env: map[string]string{"GOBLOX_LOW_MEMORY": "", "GOBLOX_CHECKER_WAVE": "10", "GOBLOX_EVICT_ASTS": ""}},
		{name: "wave10/incremental", incremental: true, env: map[string]string{"GOBLOX_LOW_MEMORY": "", "GOBLOX_CHECKER_WAVE": "10", "GOBLOX_EVICT_ASTS": ""}},
		{name: "lowMemory/watch", incremental: true, watch: true, env: map[string]string{"GOBLOX_LOW_MEMORY": "1", "GOBLOX_CHECKER_WAVE": "", "GOBLOX_EVICT_ASTS": ""}},
	}
	overrides := func() project.PartialProjectOptions {
		return project.PartialProjectOptions{"logTruthyChanges": true}
	}
	for _, withError := range []bool{false, true} { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
		t.Run(fmt.Sprintf("withError=%v", withError), func(t *testing.T) {
			files := evictionFiles(withError)
			want, wantStderr := runSnippetBuild(t, writeSnippetProject(t, files), snippetBuild{name: "noEviction", env: noEviction}, overrides())
			// the warnings are printed (an error stops some of them)
			if n := strings.Count(want, "warning"); n < 10 {
				t.Fatalf("the build without eviction printed %d warnings:\n%s", n, want)
			}
			if withError != strings.Contains(want, "@ts-ignore") {
				t.Fatalf("the build without eviction printed:\n%s", want)
			}
			if runtime.GOOS == "windows" && !strings.Contains(want, "\r\n") {
				t.Fatal("no \\r\\n in the output")
			}
			for _, b := range eviction {
				got, stderr := runSnippetBuild(t, writeSnippetProject(t, files), b, overrides())
				if got != want {
					t.Errorf("%s printed\n%s\nwithout eviction:\n%s", b.name, got, want)
				}
				if stderr != wantStderr {
					t.Errorf("%s stderr %q, without eviction %q", b.name, stderr, wantStderr)
				}
			}
		})
	}
}
