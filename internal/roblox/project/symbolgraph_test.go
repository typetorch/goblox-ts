package project

import (
	"strings"
	"testing"
)

func TestComputeExportSigAdditiveAndInternalHelper(t *testing.T) {
	t.Parallel()

	base := `
type Helper = number;
export declare const a: Helper;
export declare const b: string;
`
	added := `
type Helper = number;
export declare const a: Helper;
export declare const b: string;
export declare const c: boolean;
`
	helperChanged := `
type Helper = string;
export declare const a: Helper;
export declare const b: string;
`
	removed := `
type Helper = number;
export declare const a: Helper;
`

	sigBase := computeExportSig("/p/src/net.ts", base, false, "")
	sigAdded := computeExportSig("/p/src/net.ts", added, false, "")
	sigHelper := computeExportSig("/p/src/net.ts", helperChanged, false, "")
	sigRemoved := computeExportSig("/p/src/net.ts", removed, false, "")

	if sigBase.WholeOnly || sigAdded.WholeOnly || sigHelper.WholeOnly || sigRemoved.WholeOnly {
		t.Fatalf("expected non-WholeOnly signatures")
	}

	usesA := &fileImportUsage{Names: []string{"a"}}
	usesB := &fileImportUsage{Names: []string{"b"}}
	usesWhole := &fileImportUsage{Whole: true}

	// Adding export c must not affect named importers of a or b, but MUST affect namespace importers.
	if isDependentAffectedByExportDiff(sigBase, sigAdded, usesA) {
		t.Errorf("adding export c should not affect importer of a")
	}
	if isDependentAffectedByExportDiff(sigBase, sigAdded, usesB) {
		t.Errorf("adding export c should not affect importer of b")
	}
	if !isDependentAffectedByExportDiff(sigBase, sigAdded, usesWhole) {
		t.Errorf("adding export c must affect Whole importer (import *)")
	}

	// Changing private Helper must affect a (which references Helper) but NOT b.
	if !isDependentAffectedByExportDiff(sigBase, sigHelper, usesA) {
		t.Errorf("changing Helper must affect importer of a")
	}
	if isDependentAffectedByExportDiff(sigBase, sigHelper, usesB) {
		t.Errorf("changing Helper should not affect importer of b")
	}

	// Removing export b must affect b, not a.
	if !isDependentAffectedByExportDiff(sigBase, sigRemoved, usesB) {
		t.Errorf("removing export b must affect importer of b")
	}
	if isDependentAffectedByExportDiff(sigBase, sigRemoved, usesA) {
		t.Errorf("removing export b should not affect importer of a")
	}
}

func TestComputeExportSigConservativeFallbacks(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		dts  string
	}{
		{"exportStar", `export * from "./other";`},
		{"exportEquals", `declare const x: number; export = x;`},
		{"globalAug", `export {}; declare global { interface Foo {} }`},
		{"moduleAug", `export {}; declare module "foo" { export const x: number; }`},
		{"nonModule", `declare const globalVal: number;`},
	} {
		sig := computeExportSig("/p/src/m.ts", tc.dts, false, "")
		if !sig.WholeOnly {
			t.Errorf("%s: expected WholeOnly=true", tc.name)
		}
	}

	// Salt change (e.g. decoratorText) must invalidate all dependents.
	dts := `export declare class Svc {}`
	s1 := computeExportSig("/p/src/svc.ts", dts, false, "@Service()")
	s2 := computeExportSig("/p/src/svc.ts", dts, false, "@Service({ loadOrder: 1 })")
	if !isDependentAffectedByExportDiff(s1, s2, &fileImportUsage{Names: []string{"Svc"}}) {
		t.Errorf("salt change must invalidate dependents")
	}
}

func TestStripGeneratedDtsCommentsPreservesLinesAndMetadata(t *testing.T) {
	t.Parallel()

	src := "/**\n * doc line 1\n * doc line 2\n */\ninterface Foo {\n\t/** @metadata macro */\n\tbar(): void;\n\t/** plain */\n\tbaz: number;\n}\n"
	stripped := stripGeneratedDtsComments(src)

	if strings.Count(stripped, "\n") != strings.Count(src, "\n") {
		t.Fatalf("newline count changed: got %d, want %d", strings.Count(stripped, "\n"), strings.Count(src, "\n"))
	}
	if strings.Contains(stripped, "doc line 1") || strings.Contains(stripped, "plain") {
		t.Errorf("plain JSDoc comment was not stripped:\n%s", stripped)
	}
	if !strings.Contains(stripped, "@metadata macro") {
		t.Errorf("@metadata JSDoc comment was stripped:\n%s", stripped)
	}
	if !strings.Contains(stripped, "interface Foo {") || !strings.Contains(stripped, "\tbaz: number;") {
		t.Errorf("declarations altered:\n%s", stripped)
	}
}

func TestIncrementalSymbolsPath(t *testing.T) {
	t.Parallel()

	got := incrementalSymbolsPath("/proj/out/tsconfig.goblox.tsbuildinfo")
	want := "/proj/out/tsconfig.goblox.symbols.tsbuildinfo"
	if got != want {
		t.Fatalf("incrementalSymbolsPath = %q, want %q", got, want)
	}
	if incrementalSymbolsPath("") != "" {
		t.Fatalf("expected empty path for empty input")
	}
}
