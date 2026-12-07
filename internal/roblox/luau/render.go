package luau

import (
	"strconv"
	"strings"
)

// Port of LuauRenderer/render.ts and LuauRenderer/util/*.ts.

func itoa(i int) string { return strconv.Itoa(i) }

// Render returns a string that represents the given syntax node as Luau code. It is called
// recursively until the node is completely rendered.
func Render(state *RenderState, node Node) string {
	var saved strings.Builder
	saved, state.out = state.out, saved
	writeNode(state, node)
	result := state.out.String()
	state.out = saved
	return result
}

func writeNode(state *RenderState, node Node) {
	switch n := node.(type) {
	// indexable expressions
	case *Identifier:
		writeIdentifier(state, n)
	case *TemporaryIdentifier:
		writeTemporaryIdentifier(state, n)
	case *ComputedIndexExpression:
		writeComputedIndexExpression(state, n)
	case *PropertyAccessExpression:
		writePropertyAccessExpression(state, n)
	case *CallExpression:
		writeCallExpression(state, n)
	case *MethodCallExpression:
		writeMethodCallExpression(state, n)
	case *ParenthesizedExpression:
		writeParenthesizedExpression(state, n)

	// expressions
	case *None:
		Assert(false, "Cannot render None")
	case *NilLiteral:
		state.out.WriteString("nil")
	case *FalseLiteral:
		state.out.WriteString("false")
	case *TrueLiteral:
		state.out.WriteString("true")
	case *NumberLiteral:
		writeNumberLiteral(state, n)
	case *StringLiteral:
		writeStringLiteral(state, n)
	case *VarArgsLiteral:
		state.out.WriteString("...")
	case *FunctionExpression:
		writeFunctionExpression(state, n)
	case *BinaryExpression:
		writeBinaryExpression(state, n)
	case *UnaryExpression:
		writeUnaryExpression(state, n)
	case *IfExpression:
		writeIfExpression(state, n)
	case *InterpolatedString:
		writeInterpolatedString(state, n)
	case *Array:
		writeArray(state, n)
	case *Map:
		writeMap(state, n)
	case *Set:
		writeSet(state, n)
	case *MixedTable:
		writeMixedTable(state, n)

	// statements
	case *Assignment:
		writeAssignment(state, n)
	case *BreakStatement:
		writeBreakStatement(state)
	case *CallStatement:
		writeCallStatement(state, n)
	case *ContinueStatement:
		writeContinueStatement(state)
	case *DoStatement:
		writeDoStatement(state, n)
	case *WhileStatement:
		writeWhileStatement(state, n)
	case *RepeatStatement:
		writeRepeatStatement(state, n)
	case *IfStatement:
		writeIfStatement(state, n)
	case *NumericForStatement:
		writeNumericForStatement(state, n)
	case *ForStatement:
		writeForStatement(state, n)
	case *FunctionDeclaration:
		writeFunctionDeclaration(state, n)
	case *MethodDeclaration:
		writeMethodDeclaration(state, n)
	case *VariableDeclaration:
		writeVariableDeclaration(state, n)
	case *ReturnStatement:
		writeReturnStatement(state, n)
	case *Comment:
		writeComment(state, n)

	// fields
	case *MapField:
		writeMapField(state, n)
	case *InterpolatedStringPart:
		writeInterpolatedStringPart(state, n)
	default:
		panic("luau.Render: unknown node")
	}
}

// RenderAST returns a string that represents the given syntax tree as Luau code.
func RenderAST(ast *List) string {
	state := NewRenderState()
	SolveTempIds(state, ast)
	state.out.Grow(2048)
	writeStatements(state, ast)
	return state.out.String()
}

// RenderStatements renders the given list of statements. Each list node is pushed onto the state's
// list node stack while it renders, so statements can look at their next sibling.
func RenderStatements(state *RenderState, statements *List) string {
	var saved strings.Builder
	saved, state.out = state.out, saved
	writeStatements(state, statements)
	result := state.out.String()
	state.out = saved
	return result
}

func writeStatements(state *RenderState, statements *List) {
	if statements == nil {
		return
	}
	hasFinalStatement := false
	for listNode := statements.Head; listNode != nil; listNode = listNode.Next {
		if hasFinalStatement && !IsComment(listNode.Value) {
			Assert(false, "Cannot render statement after break, continue, or return!")
		}
		hasFinalStatement = hasFinalStatement || IsFinalStatement(listNode.Value)

		state.PushListNode(listNode)
		writeNode(state, listNode.Value)
		state.PopListNode()
	}
}

func writeSeparatedNodes(state *RenderState, list *List) {
	if list == nil {
		return
	}
	first := true
	for listNode := list.Head; listNode != nil; listNode = listNode.Next {
		if !first {
			state.out.WriteString(", ")
		}
		first = false
		writeNode(state, listNode.Value)
	}
}

func writeParameters(state *RenderState, parameters *List, hasDotDotDot bool) {
	writeSeparatedNodes(state, parameters)
	if hasDotDotDot {
		if parameters.IsNonEmpty() {
			state.out.WriteString(", ")
		}
		state.out.WriteString("...")
	}
}

func getSafeBracketEquals(str string) string {
	amtEquals := 0
	for strings.Contains(str, "]"+strings.Repeat("=", amtEquals)+"]") || strings.HasSuffix(str, "]"+strings.Repeat("=", amtEquals)) {
		amtEquals++
	}
	return strings.Repeat("=", amtEquals)
}
