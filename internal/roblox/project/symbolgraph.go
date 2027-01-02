package project

import (
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/compiler"
	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/execute/incremental"
	"github.com/microsoft/typescript-go/internal/parser"
	"github.com/microsoft/typescript-go/internal/roblox/nodepath"
	"github.com/microsoft/typescript-go/internal/tspath"
)

// fileExportSig summarizes a module's exported declarations at per-symbol granularity so an
// additive or unrelated export change only invalidates importers that consume the changed symbol.
type fileExportSig struct {
	WholeOnly bool              `json:"wholeOnly,omitzero"`
	MetaHash  string            `json:"metaHash,omitzero"`
	Exports   map[string]string `json:"exports,omitzero"`
}

// fileImportUsage records which exports of one target module a file consumes.
type fileImportUsage struct {
	Whole bool     `json:"whole,omitzero"`
	Names []string `json:"names,omitzero"`
}

// fileSymbolInfo is persisted per compiled source file to support symbol-level incremental
// invalidation and incremental mini-programs with cached .d.ts stubs.
type fileSymbolInfo struct {
	OrigExports     *fileExportSig              `json:"origExports,omitzero"`
	ProxyExports    *fileExportSig              `json:"proxyExports,omitzero"`
	Imports         map[string]*fileImportUsage `json:"imports,omitzero"`
	OrigDtsHash     string                      `json:"origDtsHash,omitzero"`
	ProxyDtsHash    string                      `json:"proxyDtsHash,omitzero"`
	NeedsFullSource bool                        `json:"needsFullSource,omitzero"`
	AffectsGlobal   bool                        `json:"affectsGlobal,omitzero"`
}

// dtsBlobPrefix distinguishes cached .d.ts stub blobs from plugin-printed .ts blobs in blobDir.
const dtsBlobPrefix = "dts-"

func dtsBlobKey(hash string) string {
	return dtsBlobPrefix + hash
}

// fileNeedsFullSource reports whether clean dependents of file should load its real source rather
// than its emitted .d.ts stub in an incremental mini-program (e.g. decorators or macro metadata).
func fileNeedsFullSource(file *ast.SourceFile) bool {
	if decoratorText(file) != "" {
		return true
	}
	text := file.Text()
	return strings.Contains(text, "@metadata") || strings.Contains(text, "Modding")
}

func collectBindingNames(node *ast.Node, out *[]string) {
	if node == nil {
		return
	}
	switch node.Kind {
	case ast.KindIdentifier:
		if name := node.Text(); name != "" {
			*out = append(*out, name)
		}
	case ast.KindObjectBindingPattern, ast.KindArrayBindingPattern:
		for _, el := range node.Elements() {
			if el.Kind == ast.KindBindingElement {
				collectBindingNames(el.Name(), out)
			}
		}
	}
}

// computeExportSig parses an emitted .d.ts text and hashes the transitive top-level statement
// closure of each exported name. Any global/module augmentation, export =, export *, triple-slash
// directive, or d.ts diagnostic marks WholeOnly=true so callers fall back to file-level invalidation.
func computeExportSig(fileName string, dtsText string, hasDiag bool, salt string) *fileExportSig {
	if hasDiag || dtsText == "" {
		return &fileExportSig{WholeOnly: true}
	}
	dtsName := fileName
	if !tspath.IsDeclarationFileName(dtsName) {
		dtsName = strings.TrimSuffix(strings.TrimSuffix(dtsName, ".tsx"), ".ts") + ".d.ts"
	}
	sf := parser.ParseSourceFile(ast.SourceFileParseOptions{FileName: dtsName, Path: tspath.Path(dtsName)}, dtsText, core.ScriptKindTS)
	if len(sf.Diagnostics()) > 0 || !ast.IsExternalModule(sf) || len(sf.ReferencedFiles) > 0 || len(sf.TypeReferenceDirectives) > 0 {
		return &fileExportSig{WholeOnly: true}
	}

	stmts := sf.Statements.Nodes
	n := len(stmts)
	defToStmts := map[string][]int{}
	exportToStmts := map[string][]int{}
	// reExportText holds exact per-specifier text for `export { a as b } from "./m"` so adding an
	// unrelated specifier to the same re-export list does not invalidate other specifiers.
	reExportText := map[string][]string{}
	refs := make([][]string, n)

	for i, stmt := range stmts {
		switch stmt.Kind {
		case ast.KindExportAssignment:
			ea := stmt.AsExportAssignment()
			if ea.IsExportEquals {
				return &fileExportSig{WholeOnly: true}
			}
			exportToStmts["default"] = append(exportToStmts["default"], i)
		case ast.KindExportDeclaration:
			ed := stmt.AsExportDeclaration()
			if ed.ExportClause == nil {
				// `export * from "..."`
				return &fileExportSig{WholeOnly: true}
			}
			if ed.ExportClause.Kind == ast.KindNamespaceExport {
				name := ed.ExportClause.Name().Text()
				exportToStmts[name] = append(exportToStmts[name], i)
			} else if ed.ExportClause.Kind == ast.KindNamedExports {
				if ed.ModuleSpecifier != nil {
					modText := strings.TrimSpace(dtsText[ed.ModuleSpecifier.Pos():ed.ModuleSpecifier.End()])
					for _, spec := range ed.ExportClause.Elements() {
						expName := spec.Name().Text()
						specText := strings.TrimSpace(dtsText[spec.Pos():spec.End()])
						reExportText[expName] = append(reExportText[expName], specText+" from "+modText)
					}
					continue
				}
				for _, spec := range ed.ExportClause.Elements() {
					expName := spec.Name().Text()
					exportToStmts[expName] = append(exportToStmts[expName], i)
				}
			} else {
				return &fileExportSig{WholeOnly: true}
			}
		case ast.KindModuleDeclaration:
			if ast.IsGlobalScopeAugmentation(stmt) || (stmt.Name() != nil && ast.IsStringLiteral(stmt.Name())) {
				return &fileExportSig{WholeOnly: true}
			}
			var defs []string
			if stmt.Name() != nil && stmt.Name().Text() != "" {
				defs = append(defs, stmt.Name().Text())
			}
			for _, d := range defs {
				defToStmts[d] = append(defToStmts[d], i)
			}
			if stmt.ModifierFlags()&ast.ModifierFlagsExport != 0 {
				if stmt.ModifierFlags()&ast.ModifierFlagsDefault != 0 {
					exportToStmts["default"] = append(exportToStmts["default"], i)
				} else {
					for _, d := range defs {
						exportToStmts[d] = append(exportToStmts[d], i)
					}
				}
			}
		case ast.KindImportDeclaration:
			clause := stmt.AsImportDeclaration().ImportClause
			if clause == nil {
				// Side-effect import (e.g. module augmentation)
				return &fileExportSig{WholeOnly: true}
			}
			ic := clause.AsImportClause()
			if ic.Name() != nil && ic.Name().Text() != "" {
				defToStmts[ic.Name().Text()] = append(defToStmts[ic.Name().Text()], i)
			}
			if nb := ic.NamedBindings; nb != nil {
				if nb.Kind == ast.KindNamespaceImport {
					if nb.Name() != nil && nb.Name().Text() != "" {
						defToStmts[nb.Name().Text()] = append(defToStmts[nb.Name().Text()], i)
					}
				} else if nb.Kind == ast.KindNamedImports {
					for _, el := range nb.Elements() {
						if el.Name() != nil && el.Name().Text() != "" {
							defToStmts[el.Name().Text()] = append(defToStmts[el.Name().Text()], i)
						}
					}
				}
			}
		case ast.KindImportEqualsDeclaration:
			if stmt.Name() != nil && stmt.Name().Text() != "" {
				name := stmt.Name().Text()
				defToStmts[name] = append(defToStmts[name], i)
				if stmt.ModifierFlags()&ast.ModifierFlagsExport != 0 {
					exportToStmts[name] = append(exportToStmts[name], i)
				}
			}
		case ast.KindVariableStatement:
			var defs []string
			if dl := stmt.AsVariableStatement().DeclarationList; dl != nil {
				for _, decl := range dl.AsVariableDeclarationList().Declarations.Nodes {
					collectBindingNames(decl.Name(), &defs)
				}
			}
			for _, d := range defs {
				defToStmts[d] = append(defToStmts[d], i)
			}
			if stmt.ModifierFlags()&ast.ModifierFlagsExport != 0 {
				for _, d := range defs {
					exportToStmts[d] = append(exportToStmts[d], i)
				}
			}
		case ast.KindFunctionDeclaration, ast.KindClassDeclaration, ast.KindInterfaceDeclaration,
			ast.KindTypeAliasDeclaration, ast.KindEnumDeclaration:
			var name string
			if stmt.Name() != nil {
				name = stmt.Name().Text()
			}
			if name != "" {
				defToStmts[name] = append(defToStmts[name], i)
			}
			if stmt.ModifierFlags()&ast.ModifierFlagsExport != 0 {
				if stmt.ModifierFlags()&ast.ModifierFlagsDefault != 0 {
					exportToStmts["default"] = append(exportToStmts["default"], i)
				} else if name != "" {
					exportToStmts[name] = append(exportToStmts[name], i)
				}
			}
		case ast.KindEmptyStatement:
			// declares and exports nothing
		default:
			// Unexpected top-level statement in .d.ts: fall back conservatively
			return &fileExportSig{WholeOnly: true}
		}

		// Collect all identifier texts appearing anywhere in stmt as a sound over-approximation of refs
		seenRef := map[string]bool{}
		var collectRefs ast.Visitor
		collectRefs = func(node *ast.Node) bool {
			if ast.IsIdentifier(node) {
				if t := node.Text(); t != "" && !seenRef[t] {
					seenRef[t] = true
					refs[i] = append(refs[i], t)
				}
				return false
			}
			node.ForEachChild(collectRefs)
			return false
		}
		stmt.ForEachChild(collectRefs)
	}

	exports := make(map[string]string, len(exportToStmts)+len(reExportText))
	allExportNames := map[string]bool{}
	for name := range exportToStmts {
		allExportNames[name] = true
	}
	for name := range reExportText {
		allExportNames[name] = true
	}

	visited := make([]bool, n)
	var queue []int
	var closure []int
	var sb strings.Builder
	for expName := range allExportNames {
		clear(visited)
		queue = queue[:0]
		closure = closure[:0]
		for _, idx := range exportToStmts[expName] {
			if !visited[idx] {
				visited[idx] = true
				queue = append(queue, idx)
			}
		}
		for len(queue) > 0 {
			curr := queue[0]
			queue = queue[1:]
			closure = append(closure, curr)
			for _, ref := range refs[curr] {
				for _, defIdx := range defToStmts[ref] {
					if !visited[defIdx] {
						visited[defIdx] = true
						queue = append(queue, defIdx)
					}
				}
			}
		}
		slices.Sort(closure)
		sb.Reset()
		for _, idx := range closure {
			sb.WriteString(strings.TrimSpace(dtsText[stmts[idx].Pos():stmts[idx].End()]))
			sb.WriteByte(0)
		}
		if reExps := reExportText[expName]; len(reExps) > 0 {
			slices.Sort(reExps)
			for _, rt := range reExps {
				sb.WriteString("reexport:")
				sb.WriteString(rt)
				sb.WriteByte(0)
			}
		}
		exports[expName] = incremental.ComputeHash(sb.String(), false)
	}

	metaHash := ""
	if salt != "" {
		metaHash = incremental.ComputeHash(salt, false)
	}
	return &fileExportSig{
		MetaHash: metaHash,
		Exports:  exports,
	}
}

// extractImportUsage records which exports of each resolved target module file consumes.
func extractImportUsage(program *compiler.Program, file *ast.SourceFile) map[string]*fileImportUsage {
	imports := file.Imports()
	if len(imports) == 0 {
		return nil
	}
	type acc struct {
		whole bool
		names map[string]bool
	}
	byTarget := map[string]*acc{}
	getAcc := func(target string) *acc {
		a := byTarget[target]
		if a == nil {
			a = &acc{}
			byTarget[target] = a
		}
		return a
	}
	addName := func(a *acc, name string) {
		if a.whole || name == "" {
			return
		}
		if a.names == nil {
			a.names = map[string]bool{name: true}
		} else {
			a.names[name] = true
		}
	}

	for _, spec := range imports {
		resolved := program.GetResolvedModuleFromModuleSpecifier(file, spec)
		if resolved == nil || resolved.ResolvedFileName == "" {
			continue
		}
		a := getAcc(resolved.ResolvedFileName)
		if a.whole {
			continue
		}
		parent := spec.Parent
		if parent == nil {
			a.whole = true
			continue
		}
		switch parent.Kind {
		case ast.KindImportDeclaration:
			clause := parent.AsImportDeclaration().ImportClause
			if clause == nil {
				a.whole = true
				continue
			}
			ic := clause.AsImportClause()
			if ic.Name() != nil {
				addName(a, "default")
			}
			if nb := ic.NamedBindings; nb != nil {
				if nb.Kind == ast.KindNamedImports {
					for _, el := range nb.Elements() {
						impName := el.Name().Text()
						if pn := el.PropertyName(); pn != nil {
							impName = pn.Text()
						}
						addName(a, impName)
					}
				} else {
					a.whole = true
				}
			}
		case ast.KindExportDeclaration:
			clause := parent.AsExportDeclaration().ExportClause
			if clause != nil && clause.Kind == ast.KindNamedExports {
				for _, el := range clause.Elements() {
					impName := el.Name().Text()
					if pn := el.PropertyName(); pn != nil {
						impName = pn.Text()
					}
					addName(a, impName)
				}
			} else {
				a.whole = true
			}
		default:
			// import = require(...), import(...), typeof import(...), JSDoc @import, etc.
			a.whole = true
		}
	}

	if len(byTarget) == 0 {
		return nil
	}
	result := make(map[string]*fileImportUsage, len(byTarget))
	for target, a := range byTarget {
		if a.whole {
			result[target] = &fileImportUsage{Whole: true}
		} else {
			names := slices.Sorted(maps.Keys(a.names))
			result[target] = &fileImportUsage{Names: names}
		}
	}
	return result
}

// isDependentAffectedByExportDiff reports whether a clean dependent whose import usage of a changed
// module is `usage` can observe the difference between oldSig and newSig.
func isDependentAffectedByExportDiff(oldSig, newSig *fileExportSig, usage *fileImportUsage) bool {
	if oldSig == nil || newSig == nil || oldSig.WholeOnly || newSig.WholeOnly {
		return true
	}
	if oldSig.MetaHash != newSig.MetaHash {
		return true
	}
	if usage == nil || usage.Whole {
		return !maps.Equal(oldSig.Exports, newSig.Exports)
	}
	for _, name := range usage.Names {
		if oldSig.Exports[name] != newSig.Exports[name] {
			return true
		}
	}
	return false
}

// sameImportTargets reports whether two import usage maps reference the exact same set of target files.
func sameImportTargets(a, b map[string]*fileImportUsage) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// readDtsStub reads and hash-verifies a cached .d.ts stub blob from blobDir.
func readDtsStub(blobDir string, hash string) (string, bool) {
	if blobDir == "" || hash == "" {
		return "", false
	}
	blob := nodepath.Join(blobDir, dtsBlobKey(hash))
	contents, err := os.ReadFile(blob)
	if err != nil {
		return "", false
	}
	text := string(contents)
	if incremental.ComputeHash(text, false) != hash {
		_ = os.Remove(blob)
		return "", false
	}
	return text, true
}
