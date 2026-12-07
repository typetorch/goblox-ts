package transform

// Port of TSTransformer/util/ensureTransformOrder.ts.

import (
	"github.com/microsoft/typescript-go/internal/ast"
	"github.com/microsoft/typescript-go/internal/roblox/luau"
)

// ensureTransformOrder is TSTransformer/util/ensureTransformOrder.ts ensureTransformOrder.
// A nil transformer is the TS default, transformExpression.
func ensureTransformOrder(state *TransformState, prereqs *Prereqs, nodes []*ast.Node, transformer func(*TransformState, *Prereqs, *ast.Node) luau.Expression) []luau.Expression {
	if len(nodes) == 0 {
		return nil
	}
	if transformer == nil {
		transformer = transformExpression
	}
	if len(nodes) == 1 {
		return []luau.Expression{transformer(state, prereqs, nodes[0])}
	}
	type expressionInfo struct {
		expression       luau.Expression
		prereqStatements *luau.List
	}
	var infoBuf [8]expressionInfo
	var capBuf [8]bool
	var expressionInfoList []expressionInfo
	var captures []bool
	if len(nodes) <= len(infoBuf) {
		expressionInfoList = infoBuf[:len(nodes)]
		captures = capBuf[:len(nodes)]
	} else {
		expressionInfoList = make([]expressionInfo, len(nodes))
		captures = make([]bool, len(nodes))
	}
	for i, node := range nodes {
		expressionPrereqs := NewPrereqs()
		expression := transformer(state, expressionPrereqs, node)
		expressionInfoList[i] = expressionInfo{expression, expressionPrereqs.Statements}
	}
	// each capture becomes a prerequisite that earlier expressions must also cross
	suffix := NO_EFFECTS
	for i := len(expressionInfoList) - 1; i >= 0; i-- {
		info := expressionInfoList[i]
		// everything commutes with no effects, and this is every call's last argument
		if suffix != NO_EFFECTS {
			effects := getEffects(info.expression)
			captures[i] = !effectsCommute(effects, suffix)
			if captures[i] {
				suffix = joinEffects(effects, suffix)
			}
		}
		suffix = joinEffects(getStatementsEffects(info.prereqStatements), suffix)
	}
	result := make([]luau.Expression, 0, len(nodes))
	for i, info := range expressionInfoList {
		prereqs.PushList(info.prereqStatements)

		if captures[i] {
			result = append(result, prereqs.PushToVar(info.expression, "exp"))
		} else {
			result = append(result, info.expression)
		}
	}
	return result
}
