package project

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeExecutable is a file of size bytes with the Go build ID id near its start ("" for none), like the text
// segment of a Go executable, and fill everywhere else.
func fakeExecutable(t *testing.T, path string, id string, fill byte, size int) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = fill
	}
	if id != "" {
		copy(data[1024:], goBuildIDPrefix+id+goBuildIDSuffix)
	}
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestFileContentIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	idA := "AAAAAAAAAAAAAAAAAAAA/BBBBBBBBBBBBBBBBBBBB/CCCCCCCCCCCCCCCCCCCC/DDDDDDDDDDDDDDDDDDDD"
	idB := "AAAAAAAAAAAAAAAAAAAA/BBBBBBBBBBBBBBBBBBBB/CCCCCCCCCCCCCCCCCCCC/EEEEEEEEEEEEEEEEEEE-"
	const size = 64 * 1024

	fakeExecutable(t, path("a.exe"), idA, 0, size)
	a := fileContentIdentity(path("a.exe"))
	if a != "buildid "+idA {
		t.Fatalf("a.exe: %q", a)
	}
	// a copy somewhere else with another date, as a reinstall or a CI restore makes it
	fakeExecutable(t, path("copy.exe"), idA, 0, size)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path("copy.exe"), later, later); err != nil {
		t.Fatal(err)
	}
	if got := fileContentIdentity(path("copy.exe")); got != a {
		t.Errorf("same executable, new date and path: %q, want %q", got, a)
	}
	// another build of the same size
	fakeExecutable(t, path("b.exe"), idB, 0, size)
	if got := fileContentIdentity(path("b.exe")); got == a {
		t.Errorf("another build of the same size has the same identity %q", got)
	}

	// without a build ID, the content
	fakeExecutable(t, path("c.exe"), "", 1, size)
	fakeExecutable(t, path("d.exe"), "", 2, size)
	c, d := fileContentIdentity(path("c.exe")), fileContentIdentity(path("d.exe"))
	if !strings.HasPrefix(c, "xxh3 ") || c == d {
		t.Errorf("no build ID, same size, other content: %q and %q", c, d)
	}
	if err := os.Chtimes(path("c.exe"), later, later); err != nil {
		t.Fatal(err)
	}
	if got := fileContentIdentity(path("c.exe")); got != c {
		t.Errorf("no build ID, new date: %q, want %q", got, c)
	}
	// a build ID the go command didn't write is not trusted
	for name, id := range map[string]string{
		"short":      "AAAA/BBBB",
		"one part":   "AAAAAAAAAAAAAAAAAAAA",
		"five parts": strings.Repeat("AAAAAAAAAAAAAAAAAAAA/", 4) + "AAAAAAAAAAAAAAAAAAAA",
		"bad char":   "AAAAAAAAAAAAAAAAAAA=/BBBBBBBBBBBBBBBBBBBB",
		"empty":      "",
	} {
		file := path("bad.exe")
		data := make([]byte, size)
		copy(data[1024:], goBuildIDPrefix+id+goBuildIDSuffix)
		if err := os.WriteFile(file, data, 0o755); err != nil {
			t.Fatal(err)
		}
		if got := fileContentIdentity(file); !strings.HasPrefix(got, "xxh3 ") {
			t.Errorf("build ID %s: %q, want the file's hash", name, got)
		}
	}
	// the build ID past what the linker's position allows is not looked for
	data := make([]byte, size)
	copy(data[goBuildIDReadSize+16:], goBuildIDPrefix+idA+goBuildIDSuffix)
	if err := os.WriteFile(path("late.exe"), data, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := fileContentIdentity(path("late.exe")); !strings.HasPrefix(got, "xxh3 ") {
		t.Errorf("late build ID: %q", got)
	}
	if got := fileContentIdentity(path("missing.exe")); got != "" {
		t.Errorf("missing executable: %q", got)
	}

	// the test binary itself is a Go executable with a build ID
	if got := executableIdentity(); !strings.HasPrefix(got, "buildid ") {
		t.Errorf("the test binary: %q, want its build ID", got)
	}
}

// TestELFBuildID: a Linux executable has its build ID in a note, not in the text that Windows and macOS have.
func TestELFBuildID(t *testing.T) {
	t.Parallel()
	const id = "AAAAAAAAAAAAAAAAAAAA/BBBBBBBBBBBBBBBBBBBB"
	note := func(owner, length uint32, text string) string {
		header := binary.LittleEndian.AppendUint32(nil, owner)
		return string(binary.LittleEndian.AppendUint32(header, length)) + goBuildIDNote + text
	}
	good := note(4, uint32(len(id)), id)
	for name, c := range map[string]struct {
		content string
		want    bool
	}{
		"note":              {"\x7fELF" + strings.Repeat("\x00", 4000) + good, true},
		"after another one": {"\x7fELF" + note(5, 4, "....") + good, true},
		"too long":          {"\x7fELF" + note(4, 1<<31, id), false},
		"cut off":           {"\x7fELF" + good[:len(good)-1], false},
		"no lengths":        {"\x7fELF" + goBuildIDNote + id, false},
		"set by hand":       {"\x7fELF" + note(4, 4, "mine"), false},
		"not ELF":           {strings.Repeat("\x00", 64) + good, false},
	} {
		file := filepath.Join(t.TempDir(), "goblox")
		if err := os.WriteFile(file, []byte(c.content), 0o755); err != nil {
			t.Fatal(err)
		}
		if got, ok := readGoBuildID(file); ok != c.want || ok && got != id {
			t.Errorf("%s: %q, %v", name, got, ok)
		}
	}
}

// TestCompilerIdentityReadsExecutableOnce: the identity is of the running code, read once per process.
func TestCompilerIdentityReadsExecutableOnce(t *testing.T) {
	t.Parallel()
	first := gobloxCompilerIdentity()
	if !strings.Contains(first, "buildid ") {
		t.Fatalf("identity %q has no build ID", first)
	}
	if again := gobloxCompilerIdentity(); again != first {
		t.Errorf("identity changed within a process: %q, then %q", first, again)
	}
}

func TestCanonicalJSON(t *testing.T) {
	t.Parallel()
	canonical := func(text string, comments bool) string {
		t.Helper()
		out, ok := canonicalJSON(text, comments)
		if !ok {
			t.Fatalf("canonicalJSON(%q, %v) gave up", text, comments)
		}
		return out
	}
	base := `{ "name": "a", "list": [1, 2.50, true, null], "nested": { "x": "y z" } }`
	for _, comments := range []bool{false, true} {
		same := []string{
			"{\"name\":\"a\",\"list\":[1,2.50,true,null],\"nested\":{\"x\":\"y z\"}}",
			"{\r\n\t\"name\" :  \"a\",\r\n\t\"list\": [\n1,\n2.50,\ntrue,\nnull\n],\n\"nested\": {\"x\": \"y z\"}\n}\n\n",
		}
		for _, text := range same {
			if a, b := canonical(base, comments), canonical(text, comments); a != b {
				t.Errorf("whitespace (comments=%v): %q != %q", comments, a, b)
			}
		}
		different := []string{
			`{ "list": [1, 2.50, true, null], "name": "a", "nested": { "x": "y z" } }`,              // key order
			`{ "name": "b", "list": [1, 2.50, true, null], "nested": { "x": "y z" } }`,              // value
			`{ "name": "a", "list": [1, 2.5, true, null], "nested": { "x": "y z" } }`,               // number spelling
			`{ "name": "\u0061", "list": [1, 2.50, true, null], "nested": { "x": "y z" } }`,         // escape
			`{ "name": "a", "list": [1, 2.50, true, null], "nested": { "x": "y  z" } }`,             // whitespace in a string
			`{ "name": "a", "list": [1, 2.50, true, null], "nested": { "x": "y z" }, }`,             // trailing comma
			`{ "name": "a", "name": "a", "list": [1, 2.50, true, null], "nested": { "x": "y z" } }`, // duplicate key
			`{ "name": "a", "list": [1, 2.50, true, null], "nested": { "x": "y z", "x": "w" } }`,
			`{ "name": "a", "list": [1 2.50, true, null], "nested": { "x": "y z" } }`, // invalid, not [12.50]
		}
		for _, text := range different {
			if canonical(text, comments) == canonical(base, comments) {
				t.Errorf("(comments=%v) %q has the canonical form of %q", comments, text, base)
			}
		}
	}
	if canonical(`[12.50]`, false) == canonical(`[1 2.50]`, false) || canonical(`[truefalse]`, false) == canonical(`[true false]`, false) {
		t.Error("whitespace between two tokens was dropped")
	}
	if canonical("[1 2]", false) != canonical("[1 \n\t 2]", false) {
		t.Error("whitespace between two tokens is not one space")
	}

	// comments, where the reader skips them
	withComments := "// top\n{ /* a */ \"name\": \"a\", // b\r\n \"list\": [1, 2.50, true, null], \"nested\": { \"x\": \"y z\" } } /* end */"
	if canonical(withComments, true) != canonical(base, true) {
		t.Errorf("comments: %q != %q", canonical(withComments, true), canonical(base, true))
	}
	if canonical("[1/* */2]", true) != canonical("[1 2]", true) {
		t.Error("a comment between two tokens is not a separator")
	}
	if canonical(`{"url": "http://x/*y*/"}`, true) != `{"url":"http://x/*y*/"}` {
		t.Error("a comment inside a string was removed")
	}
	if _, ok := canonicalJSON(withComments, false); ok {
		t.Error("comments in a plain JSON file are not raw text")
	}

	// what it can't be sure about: raw text
	for name, text := range map[string]string{
		"unterminated string":     `{"a": "b}`,
		"newline in a string":     "{\"a\": \"b\nc\"}",
		"unterminated comment":    `{"a": 1} /* `,
		"single quotes":           `{'a': 'b  c'}`,
		"byte order mark":         "\ufeff{\"a\": 1}",
		"non-ASCII whitespace":    "{\"a\":\u00a01}",
		"vertical tab":            "{\"a\":\v1}",
		"identifier":              `{"a": $b}`,
		"line separator":          "{\"a\": 1 // x\u2028, \"b\": 2}",
		"backslash at the end":    `{"a": "b\`,
		"lone slash":              `{"a": 1 / 2}`,
		"continued string":        "{\"a\": \"b\\\r\nc\"}",
		"non-ASCII outside a key": "{\"a\": \u00e9}",
	} {
		if _, ok := canonicalJSON(text, true); ok {
			t.Errorf("%s: %q was not left raw", name, text)
		}
	}
	// non-ASCII text is fine in strings and comments
	if canonical("{\"a\": \"\u00e9\u2028\"} // \u00e9", true) != "{\"a\":\"\u00e9\u2028\"}" {
		t.Error("non-ASCII in a string or a comment")
	}
}

// rewriteCacheKey rewrites the key of the cache file at path, as a goblox that computes the key another way
// would have written it, with a good checksum.
func rewriteCacheKey(t *testing.T, path string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.SplitN(strings.TrimPrefix(string(contents), incrementalCacheMagic), "\n", 2)[1]
	start := strings.Index(body, `"key":"`)
	if start < 0 {
		t.Fatalf("no key in the cache file")
	}
	start += len(`"key":"`)
	end := start + strings.Index(body[start:], `"`)
	old := sha256.Sum256([]byte("a key the old goblox computed"))
	body = body[:start] + hex.EncodeToString(old[:]) + body[end:]
	sum := sha256.Sum256([]byte(body))
	if err := os.WriteFile(path, []byte(incrementalCacheMagic+hex.EncodeToString(sum[:])+"\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestIncrementalKeyFormatting: an edit that only moves whitespace (and in tsconfig files comments) in a file of
// the incremental key compiles nothing, in the no-change build without a program too; any other change to it is
// a full build. Every step is compared with a clean build.
func TestIncrementalKeyFormatting(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	oracle := os.Getenv("GOBLOX_ORACLE")
	if oracle == "" {
		oracle = defaultOracle
	}
	rbxts := filepath.Join(oracle, "tests", "node_modules", "@rbxts")
	if _, err := os.Stat(filepath.Join(rbxts, "compiler-types")); err != nil {
		t.Skipf("no @rbxts/compiler-types in the oracle (set GOBLOX_ORACLE): %v", err)
	}
	registerLiteralDouble()
	for _, plugins := range []bool{false, true} { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
		t.Run(map[bool]string{false: "plugins=false", true: "plugins=true"}[plugins], func(t *testing.T) {
			runIncrementalKeyFormatting(t, rbxts, plugins)
		})
	}
}

func runIncrementalKeyFormatting(t *testing.T, rbxts string, plugins bool) {
	f := newIncrementalFixture(t, rbxts, plugins, true, false)
	dir := f.dir
	writeTestFile(t, dir, "src/shared/nested.project.json", `{ "name": "nested", "tree": { "$className": "Folder" } }`)
	writeTestFile(t, dir, "typetorch.json", `{ "compiler": "goblox" }`)
	writeTestFile(t, dir, "bun.lock", "{\n  \"lockfileVersion\": 1,\n  \"workspaces\": {}\n}\n")
	f.check("cold")
	total := f.session.lastCompiled
	if total < 6 {
		t.Fatalf("cold: compiled %d files", total)
	}
	f.check("no change")
	f.compiled("no change", 0)
	f.withoutProgram("no change", true)

	fast := func(step string) {
		t.Helper()
		f.check(step)
		f.compiled(step, 0)
		f.withoutProgram(step, true)
		// and again, from the state that build saved
		f.check(step + ", built again")
		f.compiled(step+", built again", 0)
		f.withoutProgram(step+", built again", true)
	}
	full := func(step string) {
		t.Helper()
		f.check(step)
		if f.session.lastCompiled != total {
			t.Errorf("%s: compiled %d files, want a full build of %d", step, f.session.lastCompiled, total)
		}
		f.check(step + ", built again")
		f.compiled(step+", built again", 0)
	}

	// tsconfig.json: JSONC
	tsconfig := readTestFile(t, dir, "tsconfig.json")
	editTestFile(t, dir, "tsconfig.json", `"strict": true,`, "\"strict\"  :\r\n\t\t\ttrue ,\n\n")
	fast("tsconfig: whitespace")
	editTestFile(t, dir, "tsconfig.json", `"include"`, "// the sources\n\t/* all of them */ \"include\"")
	fast("tsconfig: comments")
	writeTestFile(t, dir, "tsconfig.json", tsconfig)
	fast("tsconfig: back")
	editTestFile(t, dir, "tsconfig.json", "\"strict\": true,\n\t\t\"target\": \"ESNext\",", "\"target\": \"ESNext\",\n\t\t\"strict\": true,")
	full("tsconfig: key order")
	editTestFile(t, dir, "tsconfig.json", `"allowUnreachableCode": false`, `"allowUnreachableCode": true`)
	full("tsconfig: value")

	// an extended tsconfig
	writeTestFile(t, dir, "tsconfig.base.json", "{\n\t\"compilerOptions\": {\n\t\t\"noImplicitReturns\": true,\n\t\t\"noFallthroughCasesInSwitch\": true\n\t}\n}\n")
	editTestFile(t, dir, "tsconfig.json", "{\n", "{\n\t\"extends\": \"./tsconfig.base.json\",\n")
	full("extends added")
	editTestFile(t, dir, "tsconfig.base.json", "\n\t\t\"noFallthroughCasesInSwitch\": true\n", " \"noFallthroughCasesInSwitch\":true ")
	fast("extended tsconfig: whitespace")
	editTestFile(t, dir, "tsconfig.base.json", `"compilerOptions"`, "/* shared */ \"compilerOptions\" // options\n")
	fast("extended tsconfig: comments")
	editTestFile(t, dir, "tsconfig.base.json", `"noImplicitReturns": true, "noFallthroughCasesInSwitch":true`, `"noFallthroughCasesInSwitch":true, "noImplicitReturns": true`)
	full("extended tsconfig: key order")
	editTestFile(t, dir, "tsconfig.base.json", `"noImplicitReturns": true`, `"noImplicitReturns": false`)
	full("extended tsconfig: value")

	// the Rojo project: plain JSON
	project := readTestFile(t, dir, "default.project.json")
	editTestFile(t, dir, "default.project.json", `"name": "fixture",`, "\"name\":\"fixture\",\r\n\r\n")
	fast("Rojo project: whitespace")
	writeTestFile(t, dir, "default.project.json", project)
	fast("Rojo project: back")
	// a comment is a syntax error for the Rojo project check, in both builds
	editTestFile(t, dir, "default.project.json", `"name": "fixture",`, "// the game\n\"name\": \"fixture\",")
	if result := f.check("Rojo project: comment"); !result.EmitSkipped {
		t.Errorf("Rojo project: comment: the build did not fail")
	}
	writeTestFile(t, dir, "default.project.json", project)
	fast("Rojo project: comment removed")
	editTestFile(t, dir, "default.project.json",
		`"ServerScriptService": { "$className": "ServerScriptService", "server": { "$path": "out/server" } },`+"\n\t\t"+`"StarterPlayer": { "$className": "StarterPlayer", "StarterPlayerScripts": { "$className": "StarterPlayerScripts", "client": { "$path": "out/client" } } }`,
		`"StarterPlayer": { "$className": "StarterPlayer", "StarterPlayerScripts": { "$className": "StarterPlayerScripts", "client": { "$path": "out/client" } } },`+"\n\t\t"+`"ServerScriptService": { "$className": "ServerScriptService", "server": { "$path": "out/server" } }`)
	full("Rojo project: key order")
	editTestFile(t, dir, "default.project.json", `"name": "fixture",`, `"name": "fixture2",`)
	full("Rojo project: value")

	// a project file copied to the output keeps its raw text in the key
	editTestFile(t, dir, "src/shared/nested.project.json", `"name": "nested",`, "\"name\": \"nested\",\n")
	full("nested project: whitespace")
	editTestFile(t, dir, "src/shared/nested.project.json", `"nested"`, `"nested2"`)
	full("nested project: value")

	// package.json: plain JSON, every field of it can reach the output through $package
	editTestFile(t, dir, "package.json", `"name": "fixture"`, "\n\t\"name\" : \"fixture\"\n")
	fast("package.json: whitespace")
	editTestFile(t, dir, "package.json", `{`, "{ // a comment\n")
	full("package.json: comment")
	writeTestFile(t, dir, "package.json", `{ "name": "fixture", "version": "1.0.0" }`)
	full("package.json: value")
	writeTestFile(t, dir, "package.json", `{ "version": "1.0.0", "name": "fixture" }`)
	full("package.json: key order")
	writeTestFile(t, dir, "package.json", `{ "version": "1.0.0", "name": "fixture", }`)
	full("package.json: trailing comma")
	writeTestFile(t, dir, "package.json", `{ "version": "1.0.0",   "name": "fixture", }`)
	fast("package.json: invalid, whitespace")
	writeTestFile(t, dir, "package.json", `{ "version": "1.0.0", "name": "fixture" }`)
	full("package.json: valid again")

	// typetorch.json: plain JSON
	editTestFile(t, dir, "typetorch.json", `{ "compiler": "goblox" }`, "{\n  \"compiler\": \"goblox\"\n}\n")
	fast("typetorch.json: whitespace")
	writeTestFile(t, dir, "typetorch.json", "{\n  \"compiler\": \"goblox\", \"watch\": false\n}\n")
	full("typetorch.json: value")
	writeTestFile(t, dir, "typetorch.json", "{\n  \"watch\": false, \"compiler\": \"goblox\"\n}\n")
	full("typetorch.json: key order")
	writeTestFile(t, dir, "typetorch.json", `{ "compiler": "goblox }`)
	full("typetorch.json: invalid")
	writeTestFile(t, dir, "typetorch.json", `{ "compiler":   "goblox }`)
	full("typetorch.json: invalid, whitespace")

	// a lockfile stands for node_modules: any change is a full build
	editTestFile(t, dir, "bun.lock", "  \"lockfileVersion\": 1,\n", "  \"lockfileVersion\":   1,\n")
	full("bun.lock: whitespace")
	editTestFile(t, dir, "bun.lock", `"lockfileVersion":   1`, `"lockfileVersion": 2`)
	full("bun.lock: value")

	// a cache file from a goblox that computed the key another way
	rewriteCacheKey(t, filepath.Join(dir, "out", "tsconfig.goblox.tsbuildinfo"))
	full("cache with another key")
}
