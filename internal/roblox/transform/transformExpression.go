package transform

// Port of TSTransformer/nodes/expressions/transformExpression.ts.

import (
	"slices"

	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/roblox/diagnostics"
	"github.com/microsoft/typescript-go/internal/roblox/luau"
)

// ExpressionTransformer is the dispatch signature of TRANSFORMER_BY_KIND.
type ExpressionTransformer = func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression

func expressionNoEmit(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
	return luau.NewNone()
}

func expressionDiagnostic(factory *diagnostics.DiagnosticFactory) ExpressionTransformer {
	return func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
		DiagnosticService.AddDiagnostic(factory.Create(node))
		return luau.NewNone()
	}
}

var expressionTransformerByKind map[ast.Kind]ExpressionTransformer

func init() {
	expressionTransformerByKind = map[ast.Kind]ExpressionTransformer{
		// banned expressions
		ast.KindBigIntLiteral:            expressionDiagnostic(diagnostics.Errors.NoBigInt),
		ast.KindNullKeyword:              expressionDiagnostic(diagnostics.Errors.NoNullLiteral),
		ast.KindPrivateIdentifier:        expressionDiagnostic(diagnostics.Errors.NoPrivateIdentifier),
		ast.KindRegularExpressionLiteral: expressionDiagnostic(diagnostics.Errors.NoRegex),
		ast.KindTypeOfExpression:         expressionDiagnostic(diagnostics.Errors.NoTypeOfExpression),

		// skip transforms
		ast.KindImportKeyword: expressionNoEmit,

		// regular transforms
		ast.KindArrayLiteralExpression: transformArrayLiteralExpression,
		ast.KindArrowFunction:          withoutPrereqs(transformFunctionExpression),
		ast.KindAsExpression:           transformTypeExpression,
		ast.KindAwaitExpression: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformAwaitExpression(state, prereqs, node)
		},
		ast.KindBinaryExpression:            transformBinaryExpression,
		ast.KindCallExpression:              transformCallExpression,
		ast.KindClassExpression:             transformClassExpression,
		ast.KindConditionalExpression:       transformConditionalExpression,
		ast.KindDeleteExpression:            transformDeleteExpression,
		ast.KindElementAccessExpression:     transformElementAccessExpression,
		ast.KindExpressionWithTypeArguments: transformTypeExpression,
		ast.KindFalseKeyword: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformFalseKeyword()
		},
		ast.KindFunctionExpression: withoutPrereqs(transformFunctionExpression),
		ast.KindIdentifier:         withoutPrereqs(transformIdentifier),
		ast.KindJsxElement:         transformJsxElement,
		ast.KindJsxExpression:      transformJsxExpression,
		ast.KindJsxFragment: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformJsxFragment(state, prereqs, node)
		},
		ast.KindJsxSelfClosingElement: transformJsxSelfClosingElement,
		ast.KindNewExpression:         transformNewExpression,
		ast.KindNonNullExpression:     transformTypeExpression,
		ast.KindNoSubstitutionTemplateLiteral: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformNoSubstitutionTemplateLiteral(state, node)
		},
		ast.KindNumericLiteral: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformNumericLiteral(state, node)
		},
		ast.KindObjectLiteralExpression: transformObjectLiteralExpression,
		ast.KindOmittedExpression: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformOmittedExpression()
		},
		ast.KindParenthesizedExpression: transformParenthesizedExpression,
		ast.KindPostfixUnaryExpression: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformPostfixUnaryExpression(state, prereqs, node)
		},
		ast.KindPrefixUnaryExpression:    transformPrefixUnaryExpression,
		ast.KindPropertyAccessExpression: transformPropertyAccessExpression,
		ast.KindSatisfiesExpression:      transformTypeExpression,
		ast.KindSpreadElement: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformSpreadElement(state, prereqs, node)
		},
		ast.KindStringLiteral: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformStringLiteral(state, node)
		},
		ast.KindSuperKeyword: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformSuperKeyword()
		},
		ast.KindTaggedTemplateExpression: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformTaggedTemplateExpression(state, prereqs, node)
		},
		ast.KindTemplateExpression: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformTemplateExpression(state, prereqs, node)
		},
		ast.KindThisKeyword: withoutPrereqs(transformThisExpression),
		ast.KindTrueKeyword: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformTrueKeyword()
		},
		ast.KindTypeAssertionExpression: transformTypeExpression,
		ast.KindVoidExpression: func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
			return transformVoidExpression(state, prereqs, node)
		},
		ast.KindYieldExpression: transformYieldExpression,
	}
}

// withoutPrereqs is TSTransformer/util/withoutPrereqs.ts: it adapts transforms that cannot emit caller
// prerequisites to the dispatch signature.
func withoutPrereqs[U luau.Expression](transform func(state *TransformState, node *ast.Node) U) ExpressionTransformer {
	return func(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
		return transform(state, node)
	}
}

// isSyntacticallyPrimitive is whether the type of node is a boolean, number or string whatever the checker
// says. Such a type has no call signatures either, so transformExpression doesn't need to ask for it.
func isSyntacticallyPrimitive(node *ast.Node) bool {
	switch node.Kind {
	case ast.KindNumericLiteral, ast.KindStringLiteral, ast.KindNoSubstitutionTemplateLiteral,
		ast.KindTrueKeyword, ast.KindFalseKeyword:
		return true
	case ast.KindPrefixUnaryExpression:
		return node.AsPrefixUnaryExpression().Operator == ast.KindExclamationToken
	case ast.KindBinaryExpression:
		switch node.AsBinaryExpression().OperatorToken.Kind {
		case ast.KindEqualsEqualsToken, ast.KindEqualsEqualsEqualsToken,
			ast.KindExclamationEqualsToken, ast.KindExclamationEqualsEqualsToken,
			ast.KindLessThanToken, ast.KindLessThanEqualsToken,
			ast.KindGreaterThanToken, ast.KindGreaterThanEqualsToken:
			return true
		}
	}
	return false
}

// isDataLiteral is whether the type transformExpression would ask for (state.GetType: the type of the outermost
// wrapper around node) is the own type of an object or array literal: an object, array or tuple type, which
// is neither primitive nor callable, so validateMethodExpression and markPrimitiveValue would do nothing.
// Asking for it is not cheap: the checker checks the whole literal again, at every level of nesting.
//
// The wrappers between the literal and that outermost one must keep its type: parentheses, `!`, `satisfies`
// and `as const`. Another `as` or `<T>` can assert any type, callable ones included. An object spread of a
// generic value can make the literal's type that value's type (`{ ...t }` is `T`), so such literals only
// count outside generic functions and classes, where no expression has a type parameter in its type.
func isDataLiteral(node *ast.Node) bool {
	inner := skipDownwards(node)
	switch inner.Kind {
	case ast.KindArrayLiteralExpression:
		// always an array or tuple type
	case ast.KindObjectLiteralExpression:
		if hasSpreadAssignment(inner) && isInGenericScope(inner) {
			return false
		}
	default:
		return false
	}
	for outer := skipUpwards(node); inner != outer; inner = inner.Parent {
		switch parent := inner.Parent; parent.Kind {
		case ast.KindParenthesizedExpression, ast.KindNonNullExpression, ast.KindSatisfiesExpression:
			// these keep the literal's type
		default:
			if !ast.IsConstAssertion(parent) {
				return false
			}
		}
	}
	return true
}

func hasSpreadAssignment(objectLiteral *ast.Node) bool {
	return slices.ContainsFunc(objectLiteral.AsObjectLiteralExpression().Properties.Nodes, ast.IsSpreadAssignment)
}

// isInGenericScope is whether an enclosing declaration has type parameters, or is a class (whose `this`
// type is a type parameter).
func isInGenericScope(node *ast.Node) bool {
	for p := node.Parent; p != nil; p = p.Parent {
		if ast.IsClassLike(p) {
			return true
		}
		if f := p.FunctionLikeData(); f != nil && f.TypeParameters != nil && len(f.TypeParameters.Nodes) > 0 {
			return true
		}
	}
	return false
}

func transformExpression(state *TransformState, prereqs *Prereqs, node *ast.Node) luau.Expression {
	transformer := expressionTransformerByKind[node.Kind]
	if transformer != nil {
		expression := transformer(state, prereqs, node)
		if isSyntacticallyPrimitive(node) {
			markPrimitiveValue(expression)
			return expression
		}
		if isDataLiteral(node) {
			return expression
		}
		t := state.GetType(node)
		validateMethodExpression(state, node, t)
		if getOrSetDefault(state.MultiTransformState.IsPrimitiveTypeCache, t, func() bool {
			return isDefinitelyType(t, isBooleanType, isNumberType, isStringType, isUndefinedType)
		}) {
			markPrimitiveValue(expression)
		}
		return expression
	}
	assert(false, "Unknown expression: "+getKindName(node.Kind))
	return nil
}
