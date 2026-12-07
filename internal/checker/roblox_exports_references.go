package checker

import (
	"github.com/microsoft/typescript-go/internal/ast"
)

// Exports for goblox-ts (internal/roblox), like roblox_exports.go: a separate file only so that
// concurrent goblox agents do not conflict on its import block.

// EachSymbolReferenceInFile is TypeScript's FindAllReferences.Core.eachSymbolReferenceInFile. It calls
// cb for every reference to the symbol of definition inside searchContainer (the whole file when nil),
// except definition itself, and returns true as soon as cb returns true.
func (c *Checker) EachSymbolReferenceInFile(definition *ast.Node, sourceFile *ast.SourceFile, cb func(token *ast.Node) bool, searchContainer *ast.Node) bool {
	var symbol *ast.Symbol
	if definition.Parent != nil && definition.Parent.Parent != nil && ast.IsParameterPropertyDeclaration(definition.Parent, definition.Parent.Parent) {
		symbol, _ = c.GetSymbolsOfParameterPropertyDeclaration(definition.Parent, definition.Text())
	} else {
		symbol = c.GetSymbolAtLocation(definition)
	}
	if symbol == nil {
		return false
	}
	if searchContainer == nil {
		searchContainer = sourceFile.AsNode()
	}
	defText := definition.Text()
	if defText == "" {
		return false
	}
	found := false
	var visit ast.Visitor
	visit = func(node *ast.Node) bool {
		if found {
			return true
		}
		if ast.IsIdentifier(node) {
			if node != definition && node.Text() == defText {
				referenceSymbol := c.GetSymbolAtLocation(node)
				if referenceSymbol == symbol ||
					c.GetShorthandAssignmentValueSymbol(node.Parent) == symbol ||
					(ast.IsExportSpecifier(node.Parent) &&
						c.getLocalSymbolForExportSpecifier(node.AsIdentifier(), referenceSymbol, node.Parent.AsExportSpecifier()) == symbol) {
					if cb(node) {
						found = true
						return true
					}
				}
			}
			return false
		}
		return node.ForEachChild(visit)
	}
	visit(searchContainer)
	return found
}

// IsSymbolReferencedInFileWithin is TypeScript's FindAllReferences.Core.isSymbolReferencedInFile with
// its searchContainer argument (nil searches the whole file).
func (c *Checker) IsSymbolReferencedInFileWithin(definition *ast.Node, sourceFile *ast.SourceFile, searchContainer *ast.Node) bool {
	return c.EachSymbolReferenceInFile(definition, sourceFile, func(*ast.Node) bool { return true }, searchContainer)
}
