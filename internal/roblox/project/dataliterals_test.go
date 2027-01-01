package project

import (
	"strings"
	"testing"
)

// transformExpression doesn't ask for the type of an object or array literal whose type is its own
// (isDataLiteral). These are the literals whose type is not: it must still check them for method / function
// mismatches, and the ones it skips must compile as before.
func TestDataLiteralMethodChecks(t *testing.T) { //nolint:paralleltest // Build uses the global LogService and DiagnosticService.
	const method = "Attempted to assign method where non-method was expected."
	const types = "interface HasM {\n\tm(): void;\n}\ntype Method = HasM[\"m\"];\ntype Callback = () => void;\n"
	for _, c := range []struct {
		name   string
		source string
		// the method / function mismatches the original transformExpression reports, and no other diagnostic
		want int
	}{
		{"as", "const f: Callback = {} as Method;\nprint(f);\n", 1},
		{"parenthesized as", "const f: Callback = (({}) as Method);\nprint(f);\n", 1},
		{"as inside satisfies", "const f: Callback = ({} as Method) satisfies Method;\nprint(f);\n", 1},
		{"array as", "const f: Callback = [] as unknown as Method;\nprint(f);\n", 1},
		// `{ ...t }` is `T`, and both it and `t` are reported
		{"generic spread", "function g<T extends Method>(t: T) {\n\tconst f: Callback = { ...t };\n\tprint(f);\n}\nprint(g);\n", 2},
		{"class spread", "class K {\n\tm() {\n\t\tconst o = { ...this };\n\t\tprint(o);\n\t}\n}\nprint(K);\n", 0},
		{"method element", "const fs: Array<Callback> = [{} as Method];\nprint(fs);\n", 1},
		{"method property", "const o: { f: Callback } = { f: {} as Method };\nprint(o);\n", 1},
		{"nested method property", "const o: { a: { f: Callback } } = { a: { f: {} as Method } };\nprint(o);\n", 1},
		{"satisfies", "const o = { a: 1, b: { c: [1, 2] } } satisfies { a: number; b: unknown };\nprint(o);\n", 0},
		{"as const", "const o = { a: [1, { b: 2 }] } as const;\nprint(o);\n", 0},
		{"non-null", "const o = { a: 1 }!;\nprint(o);\n", 0},
		{"spread", "const BASE = { a: 1 };\nconst o = [{ ...BASE, b: 2 }, { ...BASE, b: 3 }];\nprint(o);\n", 0},
	} {
		result, dir := buildMinimalProject(t, minimalTypes, minimalCompilerTypes, map[string]string{
			"src/shared/main.ts": types + c.source + "export {};\n",
		})
		if len(result.Panics) > 0 {
			t.Fatalf("%s: panics: %v", c.name, result.Panics)
		}
		lines := diagnosticLines(result.Diagnostics)
		methods := 0
		for _, line := range lines {
			if strings.Contains(line, method) {
				methods++
			}
		}
		if methods != c.want || len(lines) != c.want {
			t.Errorf("%s: want %d method diagnostics and no other, got:\n%s", c.name, c.want, strings.Join(lines, "\n"))
		}
		if c.want == 0 {
			readTestFile(t, dir, "out/shared/main.luau")
		}
	}
}
