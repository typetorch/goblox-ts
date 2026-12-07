package transform

// Port of TSTransformer/util/evaluation/bindings.ts.

import (
	"github.com/microsoft/typescript-go/internal/ast"
)

func enclosingFunction(node *ast.Node) *ast.Node {
	return getAncestor(node.Parent, ast.IsFunctionLike)
}

type BindingUsage struct {
	Captured         map[*ast.Symbol]bool
	WrittenByClosure map[*ast.Symbol]bool
}

func getBindingUsage(state *TransformState, sourceFile *ast.SourceFile) *BindingUsage {
	if sourceFile == state.SourceFile && state.bindingUsage != nil {
		return state.bindingUsage
	}
	cache := state.MultiTransformState.BindingUsageBySourceFile
	usage := cache[sourceFile]
	if usage == nil {
		captured := map[*ast.Symbol]bool{}
		writtenByClosure := map[*ast.Symbol]bool{}
		var currentFn *ast.Node
		var visit func(node *ast.Node) bool
		visit = func(node *ast.Node) bool {
			switch node.Kind {
			case ast.KindInterfaceDeclaration, ast.KindTypeAliasDeclaration,
				ast.KindImportDeclaration, ast.KindExportDeclaration:
				return false
			}
			if ast.IsTypeNode(node) {
				return false
			}
			if ast.IsIdentifier(node) {
				// Skip property names in non-shorthand positions where the identifier is never a value binding reference
				if parent := node.Parent; parent != nil {
					switch parent.Kind {
					case ast.KindPropertyAccessExpression:
						if parent.Name() == node {
							return false
						}
					case ast.KindPropertyAssignment, ast.KindMethodDeclaration, ast.KindPropertyDeclaration,
						ast.KindGetAccessor, ast.KindSetAccessor, ast.KindEnumMember:
						if parent.Name() == node {
							return false
						}
					}
				}
				var symbol *ast.Symbol
				if sourceFile == state.SourceFile {
					symbol = state.GetSymbol(node)
				} else if ast.IsShorthandPropertyAssignment(node.Parent) {
					symbol = state.TypeChecker.GetShorthandAssignmentValueSymbol(node.Parent)
				} else {
					symbol = state.TypeChecker.GetSymbolAtLocation(node)
				}
				if symbol != nil {
					declaration := symbol.ValueDeclaration
					if declaration != nil &&
						ast.GetSourceFileOfNode(declaration) == sourceFile &&
						enclosingFunction(declaration) != currentFn {
						captured[symbol] = true
						if ast.IsAssignmentTarget(node) {
							writtenByClosure[symbol] = true
						}
					}
				}
				return false
			}
			if ast.IsFunctionLike(node) {
				prevFn := currentFn
				currentFn = node
				node.ForEachChild(visit)
				currentFn = prevFn
				return false
			}
			node.ForEachChild(visit)
			return false
		}
		visit(sourceFile.AsNode())
		usage = &BindingUsage{Captured: captured, WrittenByClosure: writtenByClosure}
		if sourceFile == state.SourceFile {
			state.bindingUsage = usage
		} else {
			cache[sourceFile] = usage
		}
	}
	return usage
}

// getBindingKey is TSTransformer/util/evaluation/bindings.ts getBindingKey: unknown callees can only
// rebind a local if some closure has access to it.
func getBindingKey(state *TransformState, symbol *ast.Symbol, reference *ast.Node) *BindingKey {
	cache := state.MultiTransformState.BindingKeys
	if existing := cache[symbol]; existing != nil {
		return existing
	}
	sourceFile := ast.GetSourceFileOfNode(reference)
	usage := getBindingUsage(state, sourceFile)
	declaration := symbol.ValueDeclaration
	external := declaration == nil || ast.GetSourceFileOfNode(declaration) != sourceFile
	key := &BindingKey{
		Captured:         external || usage.Captured[symbol],
		WrittenByClosure: external || usage.WrittenByClosure[symbol],
	}
	cache[symbol] = key
	return key
}
