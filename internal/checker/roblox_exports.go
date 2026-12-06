package checker

import (
	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/jsnum"
)

// Exports for goblox-ts (internal/roblox): checker helpers that TypeScript's public API exposes but
// typescript-go keeps unexported. This is the only upstream package goblox-ts adds a file to; keep
// every such export here so upstream merges conflict in one place.

// GetIndexTypeOfType is TypeScript's checker.getIndexTypeOfType.
func (c *Checker) GetIndexTypeOfType(t *Type, keyType *Type) *Type {
	return c.getIndexTypeOfType(t, keyType)
}

// GetStringLiteralType is TypeScript's checker.getStringLiteralType.
func (c *Checker) GetStringLiteralType(value string) *Type {
	return c.getStringLiteralType(value)
}

// GetConstraintOfType is TypeScript's checker.getConstraintOfType.
func (c *Checker) GetConstraintOfType(t *Type) *Type {
	return c.getConstraintOfType(t)
}

// GetTypeOfAssignmentPattern is TypeScript's checker.getTypeOfAssignmentPattern.
func (c *Checker) GetTypeOfAssignmentPattern(expr *ast.Node) *Type {
	return c.getTypeOfAssignmentPattern(expr)
}

// CreateArrayType is TypeScript's checker.createArrayType.
func (c *Checker) CreateArrayType(elementType *Type) *Type {
	return c.createArrayType(elementType)
}

// GetTrueType is TypeScript's checker.getTrueType() (a field in typescript-go). Without the `fresh`
// argument TypeScript returns the regular literal type, which is what declared `true` types resolve to.
func (c *Checker) GetTrueType() *Type { return c.regularTrueType }

// GetFalseType is TypeScript's checker.getFalseType() (a field in typescript-go), the regular literal type.
func (c *Checker) GetFalseType() *Type { return c.regularFalseType }

// Checker is TypeScript's Type.checker: the checker that created t.
func (t *Type) Checker() *Checker { return t.checker }

// GetAwaitedType is TypeScript's checker.getAwaitedType.
func (c *Checker) GetAwaitedType(t *Type) *Type {
	return c.getAwaitedType(t)
}

// GetNumberLiteralType is TypeScript's checker.getNumberLiteralType.
func (c *Checker) GetNumberLiteralType(value jsnum.Number) *Type {
	return c.getNumberLiteralType(value)
}

// Root is TypeScript's ConditionalType.root.
func (t *ConditionalType) Root() *ConditionalRoot { return t.root }

// Node is TypeScript's ConditionalRoot.node.
func (r *ConditionalRoot) Node() *ast.ConditionalTypeNode { return r.node }

// CheckType is TypeScript's ConditionalRoot.checkType.
func (r *ConditionalRoot) CheckType() *Type { return r.checkType }

// The EmitResolver methods lock the checker's mutex, which the goblox transform already holds through
// Program.GetTypeCheckerForFileExclusive, so it calls these unlocked equivalents instead.

// GetJsxFactoryEntity is EmitResolver.GetJsxFactoryEntity without the checker lock.
func (c *Checker) GetJsxFactoryEntity(location *ast.Node) *ast.Node {
	return c.getJsxFactoryEntity(location)
}

// GetJsxFragmentFactoryEntity is EmitResolver.GetJsxFragmentFactoryEntity without the checker lock.
func (c *Checker) GetJsxFragmentFactoryEntity(location *ast.Node) *ast.Node {
	return c.getJsxFragmentFactoryEntity(location)
}

// MarkLinkedReferencesRecursively is EmitResolver.MarkLinkedReferencesRecursively without the checker lock.
// The type check marks the imports a file uses as values; without it (noCheck), this does.
func (c *Checker) MarkLinkedReferencesRecursively(file *ast.SourceFile) {
	if !ast.IsParseTreeNode(file.AsNode()) {
		return
	}
	var visit ast.Visitor
	visit = func(n *ast.Node) bool {
		if ast.IsImportEqualsDeclaration(n) && n.ModifierFlags()&ast.ModifierFlagsExport == 0 {
			return false // marked in a chain when referenced
		}
		if ast.IsImportDeclaration(n) {
			return false // what the other nodes mark
		}
		c.markLinkedReferences(n, ReferenceHintUnspecified, nil, nil)
		n.ForEachChild(visit)
		return false
	}
	file.ForEachChild(visit)
}

// IsReferencedAliasDeclaration is EmitResolver.IsReferencedAliasDeclaration without the checker lock.
func (c *Checker) IsReferencedAliasDeclaration(node *ast.Node) bool {
	if !c.canCollectSymbolAliasAccessibilityData || !ast.IsParseTreeNode(node) {
		return true
	}
	if ast.IsAliasSymbolDeclaration(node) {
		if symbol := c.getSymbolOfDeclaration(node); symbol != nil {
			aliasLinks := c.aliasSymbolLinks.Get(symbol)
			if aliasLinks.referenced {
				return true
			}
			target := aliasLinks.aliasTarget
			if target != nil && node.ModifierFlags()&ast.ModifierFlagsExport != 0 &&
				c.getSymbolFlags(target)&ast.SymbolFlagsValue != 0 &&
				(c.compilerOptions.ShouldPreserveConstEnums() || !isConstEnumOrConstEnumOnlyModule(target)) {
				return true
			}
		}
	}
	return false
}

// GetContextualSignature is TypeScript's checker.getContextualSignature.
func (c *Checker) GetContextualSignature(node *ast.Node) *Signature {
	return c.getContextualSignature(node)
}

// expressionTypeCache memoizes checkExpressionEx for the transform's type queries (EnableExpressionTypeCache).
type expressionTypeCache struct {
	normal   map[*ast.Node]*Type
	typeOnly map[*ast.Node]*Type
}

// EnableExpressionTypeCache memoizes the types of expressions from here on, until DisableExpressionTypeCache.
// Only for a checker whose files are already checked and whose diagnostics were already collected: the transform
// asks for the types of nested expressions over and over (GetTypeAtLocation on `a.b.c.d` checks `a.b.c`, `a.b` and
// `a` again, so a chain costs quadratic time), and nothing reads the diagnostics a repeated check would add again.
//
// A type is cached only when it can't depend on what is being checked around the expression: in normal or
// type-only mode (the modes of getTypeOfExpression and of the checks of its operands), with no contextual type or
// inference context pushed (overload resolution, inference), no control flow loop under analysis (its types are
// transient, see checkExpressionCachedEx) and no type resolution in progress (a circularity gives a temporary
// answer).
func (c *Checker) EnableExpressionTypeCache() {
	if c.expressionTypeCache == nil {
		c.expressionTypeCache = &expressionTypeCache{normal: map[*ast.Node]*Type{}, typeOnly: map[*ast.Node]*Type{}}
	}
}

// ClearExpressionTypeCache drops the cached types (between files, to bound the memory).
func (c *Checker) ClearExpressionTypeCache() {
	if c.expressionTypeCache != nil {
		clear(c.expressionTypeCache.normal)
		clear(c.expressionTypeCache.typeOnly)
	}
}

// DisableExpressionTypeCache drops the cache and stops caching.
func (c *Checker) DisableExpressionTypeCache() {
	c.expressionTypeCache = nil
}

func (c *Checker) checkExpressionExCached(node *ast.Node, checkMode CheckMode) *Type {
	if checkMode&^CheckModeTypeOnly != 0 || len(c.contextualInfos) != 0 || len(c.inferenceContextInfos) != 0 ||
		len(c.flowLoopStack) != 0 || len(c.typeResolutions) != 0 || len(c.contextualBindingPatterns) != 0 ||
		c.apparentArgumentCount != nil || c.isInferencePartiallyBlocked || c.flowAnalysisDisabled {
		return c.checkExpressionExUncached(node, checkMode)
	}
	cache := c.expressionTypeCache.normal
	if checkMode == CheckModeTypeOnly {
		cache = c.expressionTypeCache.typeOnly
	}
	if t, ok := cache[node]; ok {
		c.instantiationCount = 0
		return t
	}
	t := c.checkExpressionExUncached(node, checkMode)
	// the cache can be disabled or cleared during the check only by its owner, between queries
	if c.expressionTypeCache != nil {
		cache[node] = t
	}
	return t
}
