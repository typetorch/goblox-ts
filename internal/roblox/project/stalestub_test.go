package project

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The .d.ts stubs, d.ts signatures and export signatures of the state stand for the source of their file. A build
// that leaves one of them older than the source lets a later build check its dependents against the old shape:
// wrong Luau (x + x for strings) or missing errors, with exit code 0. These tests edit files that import each other
// in many combinations and compare every build with a clean one.

func stubTestRbxts(t *testing.T) string {
	t.Helper()
	oracle := os.Getenv("GOBLOX_ORACLE")
	if oracle == "" {
		oracle = defaultOracle
	}
	rbxts := filepath.Join(oracle, "tests", "node_modules", "@rbxts")
	if _, err := os.Stat(filepath.Join(rbxts, "compiler-types")); err != nil {
		t.Skipf("no @rbxts/compiler-types in the oracle (set GOBLOX_ORACLE): %v", err)
	}
	registerLiteralDouble()
	return rbxts
}

// stubTestMode is how the builds of a test run: one-shot builds (persist) take the mini-build for small edits,
// a watch session keeps its state in memory, and alternate mixes a watch session that writes the cache with
// one-shot builds that read it.
type stubTestMode struct {
	name      string
	plugins   bool
	persist   bool
	alternate bool
}

var stubTestModes = []stubTestMode{
	{name: "one-shot", persist: true},
	{name: "one-shot,plugins", persist: true, plugins: true},
	{name: "watch"},
	{name: "watch+one-shot,plugins", plugins: true, alternate: true},
}

type stubFixture struct {
	*incrementalFixture
	mode  stubTestMode
	watch *IncrementalSession
	steps int
}

func newStubFixture(t *testing.T, rbxts string, mode stubTestMode, files map[string]string) *stubFixture {
	t.Helper()
	f := &stubFixture{incrementalFixture: newIncrementalFixture(t, rbxts, mode.plugins, mode.persist, false), mode: mode}
	if mode.alternate {
		f.watch = &IncrementalSession{Memory: true, Persist: true}
	}
	for name, text := range files {
		writeTestFile(t, f.dir, "src/shared/"+name, text)
	}
	f.check("cold")
	return f
}

// step writes files (name -> text, "" deletes) and checks the build with a clean one.
func (f *stubFixture) step(name string, files map[string]string) *EmitResult {
	f.t.Helper()
	for file, text := range files {
		if text == "" {
			if err := os.Remove(filepath.Join(f.dir, "src", "shared", file)); err != nil {
				f.t.Fatal(err)
			}
			continue
		}
		writeTestFile(f.t, f.dir, "src/shared/"+file, text)
	}
	if f.mode.alternate {
		f.steps++
		if f.steps%2 == 0 {
			f.persist, f.watchPersist = true, false
		} else {
			f.persist, f.watchPersist = false, true
			f.session = f.watch
		}
	}
	return f.check(name)
}

type stubScenario struct {
	name  string
	files map[string]string
	steps []stubStep
}

type stubStep struct {
	name  string
	files map[string]string
}

var stubScenarios = []stubScenario{
	{
		name: "changed together",
		files: map[string]string{
			"a.ts": "export const x = 1 as number;\n",
			"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n",
		},
		steps: []stubStep{
			{"a and b", map[string]string{"a.ts": "export const x = \"s\" as string;\n", "b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n// 1\n"}},
			{"b comment", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n// 2\n"}},
			{"a back", map[string]string{"a.ts": "export const x = 1 as number;\n"}},
			{"b comment again", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n// 3\n"}},
		},
	},
	{
		name: "reverted after a build together",
		files: map[string]string{
			"a.ts": "export const x = 1 as number;\n",
			"b.ts": "import { x } from \"./a\";\nexport const n: number = x;\n",
		},
		steps: []stubStep{
			{"a and b", map[string]string{"a.ts": "export const x = \"s\" as string;\n", "b.ts": "import { x } from \"./a\";\nexport const s: string = x;\n"}},
			{"a reverted breaks b", map[string]string{"a.ts": "export const x = 1 as number;\n"}},
			{"b fixed", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const n: number = x;\n"}},
			{"b comment", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const n: number = x;\n// 1\n"}},
		},
	},
	{
		name: "chain",
		files: map[string]string{
			"a.ts": "export const x = 1 as number;\n",
			"b.ts": "import { x } from \"./a\";\nexport const y = x;\n",
			"c.ts": "import { y } from \"./b\";\nexport const z = y + y;\n",
		},
		steps: []stubStep{
			{"a, b and c", map[string]string{"a.ts": "export const x = \"s\" as string;\n", "b.ts": "import { x } from \"./a\";\nexport const y = x;\n// 1\n", "c.ts": "import { y } from \"./b\";\nexport const z = y + y;\n// 1\n"}},
			{"c comment", map[string]string{"c.ts": "import { y } from \"./b\";\nexport const z = y + y;\n// 2\n"}},
			{"a and b", map[string]string{"a.ts": "export const x = 1 as number;\n", "b.ts": "import { x } from \"./a\";\nexport const y = x;\n// 2\n"}},
			{"c comment again", map[string]string{"c.ts": "import { y } from \"./b\";\nexport const z = y + y;\n// 3\n"}},
			{"a and c", map[string]string{"a.ts": "export const x = \"s\" as string;\n", "c.ts": "import { y } from \"./b\";\nexport const z = y + y;\n// 4\n"}},
			{"b comment", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const y = x;\n// 3\n"}},
			{"b and c", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const y = x;\n// 4\n", "c.ts": "import { y } from \"./b\";\nexport const z = y + y;\n// 5\n"}},
			{"a alone", map[string]string{"a.ts": "export const x = 1 as number;\n"}},
			{"c last", map[string]string{"c.ts": "import { y } from \"./b\";\nexport const z = y + y;\n// 6\n"}},
		},
	},
	{
		name: "export star",
		files: map[string]string{
			"a.ts": "export const x = 1 as number;\n",
			"b.ts": "export * from \"./a\";\n",
			"c.ts": "import { x } from \"./b\";\nexport const z = x + x;\n",
		},
		steps: []stubStep{
			{"a and b", map[string]string{"a.ts": "export const x = \"s\" as string;\n", "b.ts": "export * from \"./a\";\n// 1\n"}},
			{"c comment", map[string]string{"c.ts": "import { x } from \"./b\";\nexport const z = x + x;\n// 1\n"}},
			{"a and c", map[string]string{"a.ts": "export const x = 1 as number;\n", "c.ts": "import { x } from \"./b\";\nexport const z = x + x;\n// 2\n"}},
			{"b comment", map[string]string{"b.ts": "export * from \"./a\";\n// 2\n"}},
			{"c comment again", map[string]string{"c.ts": "import { x } from \"./b\";\nexport const z = x + x;\n// 3\n"}},
		},
	},
	{
		name: "named re-export",
		files: map[string]string{
			"a.ts": "export const x = 1 as number;\n",
			"b.ts": "export { x } from \"./a\";\n",
			"c.ts": "import { x } from \"./b\";\nexport const z = x + x;\n",
		},
		steps: []stubStep{
			{"a and b", map[string]string{"a.ts": "export const x = \"s\" as string;\n", "b.ts": "export { x } from \"./a\";\n// 1\n"}},
			{"c comment", map[string]string{"c.ts": "import { x } from \"./b\";\nexport const z = x + x;\n// 1\n"}},
			{"a, b and c", map[string]string{"a.ts": "export const x = 1 as number;\n", "b.ts": "export { x } from \"./a\";\n// 2\n", "c.ts": "import { x } from \"./b\";\nexport const z = x + x;\n// 2\n"}},
			{"c comment again", map[string]string{"c.ts": "import { x } from \"./b\";\nexport const z = x + x;\n// 3\n"}},
		},
	},
	{
		name: "importer added with the change",
		files: map[string]string{
			"a.ts": "export const x = 1 as number;\n",
			"d.ts": "export const d = 1;\n",
		},
		steps: []stubStep{
			{"a alone, no importer", map[string]string{"a.ts": "export const x = \"s\" as string;\n"}},
			{"a and its new importer", map[string]string{"a.ts": "export const x = 1 as number;\n", "d.ts": "import { x } from \"./a\";\nexport const dd = x + x;\n"}},
			{"d comment", map[string]string{"d.ts": "import { x } from \"./a\";\nexport const dd = x + x;\n// 1\n"}},
			{"a alone", map[string]string{"a.ts": "export const x = \"s\" as string;\n"}},
			{"new file importing a", map[string]string{"e.ts": "import { x } from \"./a\";\nexport const ee = x + x;\n", "a.ts": "export const x = 1 as number;\n"}},
			{"e comment", map[string]string{"e.ts": "import { x } from \"./a\";\nexport const ee = x + x;\n// 1\n"}},
		},
	},
	{
		name: "after an error build",
		files: map[string]string{
			"a.ts": "export const x = 1 as number;\n",
			"b.ts": "import { x } from \"./a\";\nexport const n: number = x;\nexport const sum = x + x;\n",
		},
		steps: []stubStep{
			{"a changed, b breaks", map[string]string{"a.ts": "export const x = \"s\" as string;\n", "b.ts": "import { x } from \"./a\";\nexport const n: number = x;\nexport const sum = x + x;\n// 1\n"}},
			{"b still broken", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const n: number = x;\nexport const sum = x + x;\n// 2\n"}},
			{"b fixed", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n"}},
			{"b comment", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n// 3\n"}},
			{"a and b, b breaks", map[string]string{"a.ts": "export const x = 1 as number;\n", "b.ts": "import { x } from \"./a\";\nexport const s: string = x;\nexport const sum = x + x;\n"}},
			{"a fixes b", map[string]string{"a.ts": "export const x = \"s\" as string;\n"}},
			{"b comment again", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const s: string = x;\nexport const sum = x + x;\n// 4\n"}},
		},
	},
	{
		name: "type-only change",
		files: map[string]string{
			"a.ts": "export type T = number;\n",
			"b.ts": "import { T } from \"./a\";\nexport const v = 1 as unknown as T;\nexport const w = v + v;\n",
		},
		steps: []stubStep{
			{"a and b", map[string]string{"a.ts": "export type T = string;\n", "b.ts": "import { T } from \"./a\";\nexport const v = 1 as unknown as T;\nexport const w = v + v;\n// 1\n"}},
			{"b comment", map[string]string{"b.ts": "import { T } from \"./a\";\nexport const v = 1 as unknown as T;\nexport const w = v + v;\n// 2\n"}},
			{"a back", map[string]string{"a.ts": "export type T = number;\n"}},
			{"b comment again", map[string]string{"b.ts": "import { T } from \"./a\";\nexport const v = 1 as unknown as T;\nexport const w = v + v;\n// 3\n"}},
		},
	},
	{
		// TS4094: the d.ts of a has a diagnostic, so it has no stub: dependents load its source
		name: "d.ts with a diagnostic",
		files: map[string]string{
			"a.ts": "export const x = 1 as number;\n",
			"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n",
		},
		steps: []stubStep{
			{"a gets a d.ts diagnostic", map[string]string{"a.ts": "export const x = \"s\" as string;\nexport const K = class {\n\tprivate p = 1;\n};\n"}},
			{"b comment", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n// 1\n"}},
			{"a and b", map[string]string{"a.ts": "export const x = 1 as number;\nexport const K = class {\n\tprivate p = 2;\n};\n", "b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n// 2\n"}},
			{"b comment again", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n// 3\n"}},
		},
	},
}

func TestStaleStubScenarios(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	rbxts := stubTestRbxts(t)
	for _, mode := range stubTestModes { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
		for _, scenario := range stubScenarios {
			t.Run(mode.name+"/"+scenario.name, func(t *testing.T) {
				f := newStubFixture(t, rbxts, mode, scenario.files)
				for _, step := range scenario.steps {
					f.step(step.name, step.files)
				}
			})
		}
	}
}

// The mini-build stays the path of an ordinary edit: a comment in a file with importers, and a change of a file
// with its only importer, compile just the edited files.
func TestStaleStubMiniBuildStaysSmall(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	rbxts := stubTestRbxts(t)
	f := newStubFixture(t, rbxts, stubTestModes[0], map[string]string{
		"a.ts": "export const x = 1 as number;\n",
		"b.ts": "import { x } from \"./a\";\nexport const sum = x + x;\n",
		"c.ts": "import { sum } from \"./b\";\nprint(sum);\n",
	})
	f.step("a comment", map[string]string{"a.ts": "// 1\nexport const x = 1 as number;\n"})
	f.compiled("a comment", 1)
	f.step("a and b", map[string]string{"a.ts": "// 2\nexport const x = 2 as number;\n", "b.ts": "import { x } from \"./a\";\nexport const sum = x + x + 1;\n"})
	f.compiled("a and b", 2)
	f.step("b comment", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const sum = x + x + 1;\n// 1\n"})
	f.compiled("b comment", 1)

	// a state of the versions before goblox-incremental-2 may hold stale stubs: it is not used
	cachePath := filepath.Join(f.dir, "out", "tsconfig.goblox.tsbuildinfo")
	good := readTestFile(t, f.dir, "out/tsconfig.goblox.tsbuildinfo")
	if err := os.WriteFile(cachePath, []byte("goblox-incremental-1\n"+good[len(incrementalCacheMagic):]), 0o644); err != nil {
		t.Fatal(err)
	}
	f.step("state of an older version", map[string]string{"b.ts": "import { x } from \"./a\";\nexport const sum = x + x + 1;\n// 2\n"})
	if f.session.lastCompiled < 4 {
		t.Errorf("state of an older version: compiled %d files, want a full build", f.session.lastCompiled)
	}
}

// randomStubFile is one file of the random test. Its exports depend on the files it imports: w<i> on the type of
// v<dep>, p<i> passes p0's type (an alias of f0) down the chain, so q<i>'s Luau depends on f0 through unchanged files.
type randomStubFile struct {
	deps      []int
	isString  bool
	literal   int
	comments  int
	annotated bool
	star      bool
}

func (file *randomStubFile) text(i int) string {
	var b strings.Builder
	for _, dep := range file.deps {
		fmt.Fprintf(&b, "import { v%d, p%d } from \"./f%d\";\n", dep, dep, dep)
	}
	if file.star {
		fmt.Fprintf(&b, "export * from \"./f%d\";\n", file.deps[len(file.deps)-1])
	}
	typ, literal := "number", strconv.Itoa(file.literal)
	if file.isString {
		typ, literal = "string", fmt.Sprintf("%q", fmt.Sprint("s", file.literal))
	}
	fmt.Fprintf(&b, "export type T%d = %s;\n", i, typ)
	fmt.Fprintf(&b, "export const k%d = %s as T%d;\n", i, literal, i)
	fmt.Fprintf(&b, "export const v%d = k%d + k%d;\n", i, i, i)
	if len(file.deps) == 0 {
		fmt.Fprintf(&b, "export const p%d = k%d;\n", i, i)
	} else {
		fmt.Fprintf(&b, "export const p%d = p%d;\n", i, file.deps[0])
		fmt.Fprintf(&b, "export const q%d = p%d + p%d;\n", i, i, i)
	}
	for _, dep := range file.deps {
		fmt.Fprintf(&b, "export const w%d_%d = v%d + v%d;\n", i, dep, dep, dep)
	}
	if file.annotated && len(file.deps) > 0 {
		fmt.Fprintf(&b, "export const t%d: number = v%d;\n", i, file.deps[0])
	}
	for c := range file.comments {
		fmt.Fprintf(&b, "// %d\n", c)
	}
	return b.String()
}

// TestStaleStubRandom applies random sequences of type-changing and harmless edits to a few files that import
// each other, one to three files per build, and compares every build with a clean one. Fixed seed, bounded time.
func TestStaleStubRandom(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	rbxts := stubTestRbxts(t)
	maxSteps, budget := 60, 75*time.Second
	if testing.Short() {
		maxSteps, budget = 12, 20*time.Second
	}
	// GOBLOX_STUB_SEED and GOBLOX_STUB_STEPS explore more sequences than the fixed ones
	seed := uint64(20270101)
	if raw := os.Getenv("GOBLOX_STUB_SEED"); raw != "" {
		seed, _ = strconv.ParseUint(raw, 10, 64)
	}
	if raw := os.Getenv("GOBLOX_STUB_STEPS"); raw != "" {
		maxSteps, _ = strconv.Atoi(raw)
		budget = time.Duration(maxSteps) * time.Second
	}
	for mi, mode := range stubTestModes { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
		t.Run(mode.name, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, uint64(mi)))
			files := []*randomStubFile{
				{},
				{deps: []int{0}},
				{deps: []int{1}},
				{deps: []int{0, 2}},
				{deps: []int{1, 3}},
			}
			initial := map[string]string{}
			for i, file := range files {
				initial[fmt.Sprintf("f%d.ts", i)] = file.text(i)
			}
			f := newStubFixture(t, rbxts, mode, initial)
			deadline := time.Now().Add(budget)
			for step := 0; step < maxSteps && time.Now().Before(deadline) && !t.Failed(); step++ {
				edited := map[string]string{}
				var what []string
				for range 1 + rng.IntN(3) {
					i := rng.IntN(len(files))
					file := files[i]
					switch rng.IntN(5) {
					case 0, 1:
						file.isString = !file.isString
						what = append(what, fmt.Sprintf("f%d type", i))
					case 2:
						file.comments++
						what = append(what, fmt.Sprintf("f%d comment", i))
					case 3:
						file.annotated = !file.annotated
						what = append(what, fmt.Sprintf("f%d annotation", i))
					default:
						if len(file.deps) > 0 && rng.IntN(3) == 0 {
							file.star = !file.star
							what = append(what, fmt.Sprintf("f%d export star", i))
						} else {
							file.literal++
							what = append(what, fmt.Sprintf("f%d value", i))
						}
					}
					edited[fmt.Sprintf("f%d.ts", i)] = file.text(i)
				}
				f.step(fmt.Sprintf("step %d (%s)", step, strings.Join(what, ", ")), edited)
			}
		})
	}
}
