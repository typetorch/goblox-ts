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

// expressionTypeCache memoizes checkExpressionEx across checkSourceFile and the transform's type queries.
// While readEnabled is false (during checkSourceFile), checkExpressionEx still runs uncached so every
// diagnostic is emitted, and records the resulting type of non-speculative CheckModeNormal expressions.
// Once readEnabled is true (during transform and builder-signature emit), both CheckModeNormal and
// CheckModeTypeOnly read and populate the same map (CheckModeTypeOnly only suppresses diagnostics in
// checkBinaryExpression, never changing the returned *Type).
type expressionTypeCache struct {
	types       map[*ast.Node]*Type
	readEnabled bool
}

func isContextFreeCachedExpr(node *ast.Node) bool {
	switch node.Kind {
	case ast.KindIdentifier, ast.KindPropertyAccessExpression, ast.KindThisKeyword, ast.KindSuperKeyword:
		return true
	}
	return false
}

func (c *Checker) canUseExpressionTypeCache(node *ast.Node, checkMode CheckMode) bool {
	return checkMode&^CheckModeTypeOnly == 0 && (len(c.contextualInfos) == 0 || isContextFreeCachedExpr(node)) &&
		len(c.inferenceContextInfos) == 0 && len(c.flowLoopStack) == 0 && len(c.typeResolutions) == 0 &&
		len(c.contextualBindingPatterns) == 0 && c.apparentArgumentCount == nil &&
		!c.isInferencePartiallyBlocked && !c.flowAnalysisDisabled
}

// BeginRecordExpressionTypes records expression types computed during checkSourceFile without skipping any check.
func (c *Checker) BeginRecordExpressionTypes() {
	if c.expressionTypeCache == nil {
		c.expressionTypeCache = &expressionTypeCache{types: make(map[*ast.Node]*Type, 256)}
	} else {
		clear(c.expressionTypeCache.types)
		c.expressionTypeCache.readEnabled = false
	}
}

// EnableExpressionTypeCache enables reading (and continuing to populate) the cached expression types.
// Only for a checker whose file is already checked and whose diagnostics were already collected.
func (c *Checker) EnableExpressionTypeCache() {
	if c.expressionTypeCache == nil {
		c.expressionTypeCache = &expressionTypeCache{types: make(map[*ast.Node]*Type, 256), readEnabled: true}
	} else {
		c.expressionTypeCache.readEnabled = true
	}
}

// ClearExpressionTypeCache drops the cached types (between files, to bound memory).
func (c *Checker) ClearExpressionTypeCache() {
	if c.expressionTypeCache != nil {
		if len(c.expressionTypeCache.types) > 2048 {
			c.expressionTypeCache.types = make(map[*ast.Node]*Type, 256)
		} else {
			clear(c.expressionTypeCache.types)
		}
		c.expressionTypeCache.readEnabled = false
	}
}

// DisableExpressionTypeCache drops the cache and stops caching.
func (c *Checker) DisableExpressionTypeCache() {
	c.expressionTypeCache = nil
}

// PruneFileTransientCaches drops file-local control-flow and diagnostic memoization caches after a file
// is checked and transformed, and caps oversized pure relation-result caches so they do not grow unbounded
// across hundreds of files in a build.
func (c *Checker) PruneFileTransientCaches() {
	c.flowTypeCache = nil
	if len(c.flowLoopCache) > 64 {
		c.flowLoopCache = make(map[FlowLoopKey]*Type)
	} else {
		clear(c.flowLoopCache)
	}
	if len(c.flowNodeReachable) > 64 {
		c.flowNodeReachable = make(map[*ast.FlowNode]bool)
	} else {
		clear(c.flowNodeReachable)
	}
	if len(c.flowNodePostSuper) > 64 {
		c.flowNodePostSuper = make(map[*ast.FlowNode]bool)
	} else {
		clear(c.flowNodePostSuper)
	}
	c.lastFlowNode = nil
	if len(c.cachedArgumentsReferenced) > 64 {
		c.cachedArgumentsReferenced = make(map[*ast.Node]bool)
	} else {
		clear(c.cachedArgumentsReferenced)
	}
	c.reportedUnreachableNodes.Clear()
	c.nonExistentProperties.Clear()
	c.typeToStringNodebuilder = nil
	const maxRelationEntries = 32768
	for _, rel := range []*Relation{
		c.assignableRelation,
		c.subtypeRelation,
		c.strictSubtypeRelation,
		c.comparableRelation,
		c.identityRelation,
	} {
		if rel != nil && len(rel.results) > maxRelationEntries {
			rel.results = nil
		}
	}
}

func (c *Checker) getCachedExpressionType(node *ast.Node) *Type {
	cache := c.expressionTypeCache
	if !cache.readEnabled || !c.canUseExpressionTypeCache(node, CheckModeTypeOnly) {
		return nil
	}
	if t, ok := cache.types[node]; ok {
		c.instantiationCount = 0
		return t
	}
	return nil
}

func (c *Checker) checkExpressionExCached(node *ast.Node, checkMode CheckMode) *Type {
	if !c.canUseExpressionTypeCache(node, checkMode) {
		return c.checkExpressionExUncached(node, checkMode)
	}
	cache := c.expressionTypeCache
	if cache.readEnabled {
		if t, ok := cache.types[node]; ok {
			c.instantiationCount = 0
			return t
		}
	}
	t := c.checkExpressionExUncached(node, checkMode)
	// the cache can be disabled or cleared during the check only by its owner, between queries
	if c.expressionTypeCache != nil && (cache.readEnabled || checkMode == CheckModeNormal) {
		c.expressionTypeCache.types[node] = t
	}
	return t
}
