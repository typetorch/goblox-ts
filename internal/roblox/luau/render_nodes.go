package luau

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/microsoft/typescript-go/internal/jsnum"
)

// Ports of LuauRenderer/nodes/**/*.ts, writing directly into state.out to avoid intermediate allocations.

// expressions/indexable

func writeCallExpression(state *RenderState, node *CallExpression) {
	writeNode(state, node.Expression)
	state.out.WriteByte('(')
	writeSeparatedNodes(state, node.Args)
	state.out.WriteByte(')')
}

func writeComputedIndexExpression(state *RenderState, node *ComputedIndexExpression) {
	writeNode(state, node.Expression)
	if index, ok := node.Index.(*StringLiteral); ok && IsValidIdentifier(index.Value) {
		state.out.WriteByte('.')
		state.out.WriteString(index.Value)
		return
	}
	state.out.WriteByte('[')
	writeNode(state, node.Index)
	state.out.WriteByte(']')
}

func writeIdentifier(state *RenderState, node *Identifier) {
	if !IsValidIdentifier(node.Name) {
		Assert(false, `Invalid Luau Identifier: "`+node.Name+`"`)
	}
	state.out.WriteString(node.Name)
}

func writeMethodCallExpression(state *RenderState, node *MethodCallExpression) {
	if !IsValidIdentifier(node.Name) {
		Assert(false)
	}
	writeNode(state, node.Expression)
	state.out.WriteByte(':')
	state.out.WriteString(node.Name)
	state.out.WriteByte('(')
	writeSeparatedNodes(state, node.Args)
	state.out.WriteByte(')')
}

func writeParenthesizedExpression(state *RenderState, node *ParenthesizedExpression) {
	// skip nested parentheses
	expression := node.Expression
	for {
		p, ok := expression.(*ParenthesizedExpression)
		if !ok {
			break
		}
		expression = p.Expression
	}
	if IsSimple(expression) {
		writeNode(state, node.Expression)
		return
	}
	state.out.WriteByte('(')
	writeNode(state, node.Expression)
	state.out.WriteByte(')')
}

func writePropertyAccessExpression(state *RenderState, node *PropertyAccessExpression) {
	writeNode(state, node.Expression)
	nameStr := node.Name
	if IsValidIdentifier(nameStr) {
		state.out.WriteByte('.')
		state.out.WriteString(nameStr)
		return
	}
	state.out.WriteString(`["`)
	state.out.WriteString(nameStr)
	state.out.WriteString(`"]`)
}

func writeTemporaryIdentifier(state *RenderState, node *TemporaryIdentifier) {
	name := state.GetTempName(node)
	if !IsValidIdentifier(name) {
		Assert(false, `Invalid Temporary Identifier: "`+name+`"`)
	}
	state.out.WriteString(name)
}

// expressions

func writeArray(state *RenderState, node *Array) {
	if node.Members.IsEmpty() {
		state.out.WriteString("{}")
		return
	}
	state.out.WriteString("{ ")
	writeSeparatedNodes(state, node.Members)
	state.out.WriteString(" }")
}

func writeBinaryExpression(state *RenderState, node *BinaryExpression) {
	parens := needsParentheses(node)
	if parens {
		state.out.WriteByte('(')
	}
	writeNode(state, node.Left)
	state.out.WriteByte(' ')
	state.out.WriteString(string(node.Operator))
	state.out.WriteByte(' ')
	writeNode(state, node.Right)
	if parens {
		state.out.WriteByte(')')
	}
}

func writeFunctionExpression(state *RenderState, node *FunctionExpression) {
	if node.Statements.IsEmpty() {
		state.out.WriteString("function(")
		writeParameters(state, node.Parameters, node.HasDotDotDot)
		state.out.WriteString(") end")
		return
	}
	state.out.WriteString("function(")
	writeParameters(state, node.Parameters, node.HasDotDotDot)
	state.out.WriteString(")\n")
	writeBlock(state, node.Statements)
	state.out.WriteString(state.indent)
	state.out.WriteString("end")
}

func writeIfExpression(state *RenderState, node *IfExpression) {
	parens := needsParentheses(node)
	if parens {
		state.out.WriteByte('(')
	}
	state.out.WriteString("if ")
	writeNode(state, node.Condition)
	state.out.WriteString(" then ")
	writeNode(state, node.Expression)
	state.out.WriteByte(' ')

	currentAlternative := node.Alternative
	for {
		alternative, ok := currentAlternative.(*IfExpression)
		if !ok {
			break
		}
		state.out.WriteString("elseif ")
		writeNode(state, alternative.Condition)
		state.out.WriteString(" then ")
		writeNode(state, alternative.Expression)
		state.out.WriteByte(' ')
		currentAlternative = alternative.Alternative
	}

	state.out.WriteString("else ")
	writeNode(state, currentAlternative)
	if parens {
		state.out.WriteByte(')')
	}
}

func writeInterpolatedString(state *RenderState, node *InterpolatedString) {
	state.out.WriteByte('`')
	for listNode := node.Parts.Head; listNode != nil; listNode = listNode.Next {
		part := listNode.Value
		if IsInterpolatedStringPart(part) {
			writeNode(state, part)
		} else {
			state.out.WriteByte('{')
			// `{{}}` is invalid, so we wrap it in parenthesis
			if IsTable(part) {
				state.out.WriteByte('(')
				writeNode(state, part)
				state.out.WriteByte(')')
			} else {
				writeNode(state, part)
			}
			state.out.WriteByte('}')
		}
	}
	state.out.WriteByte('`')
}

func writeTableFields(state *RenderState, fields *List, writeField func(field Node)) {
	if fields.IsEmpty() {
		state.out.WriteString("{}")
		return
	}
	state.out.WriteString("{\n")
	state.pushIndent()
	for listNode := fields.Head; listNode != nil; listNode = listNode.Next {
		state.out.WriteString(state.indent)
		writeField(listNode.Value)
		state.out.WriteByte('\n')
	}
	state.popIndent()
	state.out.WriteString(state.indent)
	state.out.WriteByte('}')
}

func writeMap(state *RenderState, node *Map) {
	writeTableFields(state, node.Fields, func(field Node) {
		writeNode(state, field)
		state.out.WriteByte(',')
	})
}

func writeMixedTable(state *RenderState, node *MixedTable) {
	writeTableFields(state, node.Fields, func(field Node) {
		writeNode(state, field)
		state.out.WriteByte(',')
	})
}

func writeNumberLiteral(state *RenderState, node *NumberLiteral) {
	if IsValidNumberLiteral(node.Value) {
		state.out.WriteString(node.Value)
		return
	}
	state.out.WriteString(jsnum.FromString(strings.ReplaceAll(node.Value, "_", "")).String())
}

func writeSet(state *RenderState, node *Set) {
	writeTableFields(state, node.Members, func(member Node) {
		if s, ok := member.(*StringLiteral); ok && IsValidIdentifier(s.Value) {
			state.out.WriteString(s.Value)
			state.out.WriteString(" = true,")
			return
		}
		state.out.WriteByte('[')
		writeNode(state, member)
		state.out.WriteString("] = true,")
	})
}

// separates long-bracket string delimiters from surrounding indexing brackets to avoid ambiguous syntax
func needsBracketSpacing(node *StringLiteral) bool {
	parent := node.Parent()
	if parent == nil {
		return false
	}

	switch p := parent.(type) {
	case *MapField:
		// [ [[a]] ] = b
		return Node(node) == p.Index
	case *ComputedIndexExpression:
		// a[ [[b]] ]
		return Node(node) == p.Index
	case *Set:
		// { [ [[a]] ] = true }
		return true
	}
	return false
}

func writeStringLiteral(state *RenderState, node *StringLiteral) {
	if node.Quote != "" {
		state.out.WriteString(node.Quote)
		state.out.WriteString(node.Value)
		state.out.WriteString(node.Quote)
		return
	}

	isMultiline := strings.IndexByte(node.Value, '\n') >= 0
	if !isMultiline && strings.IndexByte(node.Value, '"') < 0 {
		state.out.WriteByte('"')
		state.out.WriteString(node.Value)
		state.out.WriteByte('"')
		return
	} else if !isMultiline && strings.IndexByte(node.Value, '\'') < 0 {
		state.out.WriteByte('\'')
		state.out.WriteString(node.Value)
		state.out.WriteByte('\'')
		return
	}
	eqStr := getSafeBracketEquals(node.Value)
	spacing := needsBracketSpacing(node)
	if spacing {
		state.out.WriteByte(' ')
	}
	state.out.WriteByte('[')
	state.out.WriteString(eqStr)
	state.out.WriteByte('[')
	state.out.WriteString(node.Value)
	state.out.WriteByte(']')
	state.out.WriteString(eqStr)
	state.out.WriteByte(']')
	if spacing {
		state.out.WriteByte(' ')
	}
}

func unaryNeedsSpace(node *UnaryExpression) bool {
	// not always needs a space
	if node.Operator == "not" {
		return true
	}

	// "--" will create a comment!
	if inner, ok := node.Expression.(*UnaryExpression); ok && inner.Operator == "-" {
		// previous expression was also "-"
		return true
	}

	return false
}

func writeUnaryExpression(state *RenderState, node *UnaryExpression) {
	parens := needsParentheses(node)
	if parens {
		state.out.WriteByte('(')
	}
	state.out.WriteString(string(node.Operator))
	if unaryNeedsSpace(node) {
		state.out.WriteByte(' ')
	}
	writeNode(state, node.Expression)
	if parens {
		state.out.WriteByte(')')
	}
}

// fields

var interpolatedStringPartRegex = regexp.MustCompile(`(\\(?:u\{[a-fA-F0-9]+\}|\r\n|[\s\S]))|([{}]|\r\n?|\n)`)

func writeInterpolatedStringPart(state *RenderState, node *InterpolatedStringPart) {
	text := node.Text
	if !strings.ContainsAny(text, "\\{}\r\n") {
		state.out.WriteString(text)
		return
	}
	// consume complete escapes so an escaped backslash cannot start a unicode escape
	last := 0
	for _, m := range interpolatedStringPartRegex.FindAllStringSubmatchIndex(text, -1) {
		state.out.WriteString(text[last:m[0]])
		if m[2] >= 0 {
			state.out.WriteString(text[m[2]:m[3]])
		} else {
			state.out.WriteByte('\\')
			state.out.WriteString(text[m[4]:m[5]])
		}
		last = m[1]
	}
	state.out.WriteString(text[last:])
}

func writeMapField(state *RenderState, node *MapField) {
	if index, ok := node.Index.(*StringLiteral); ok && IsValidIdentifier(index.Value) {
		state.out.WriteString(index.Value)
		state.out.WriteString(" = ")
		writeNode(state, node.Value)
		return
	}
	state.out.WriteByte('[')
	writeNode(state, node.Index)
	state.out.WriteString("] = ")
	writeNode(state, node.Value)
}

// statements

func writeListOrNode(state *RenderState, value ListOrNode) {
	if l, ok := value.(*List); ok {
		Assert(!l.IsEmpty())
		writeSeparatedNodes(state, l)
		return
	}
	writeNode(state, value.(Node))
}

func writeAssignment(state *RenderState, node *Assignment) {
	state.out.WriteString(state.indent)
	writeListOrNode(state, node.Left)
	state.out.WriteByte(' ')
	state.out.WriteString(string(node.Operator))
	state.out.WriteByte(' ')
	writeListOrNode(state, node.Right)
	state.out.WriteString(getEnding(state, node))
	state.out.WriteByte('\n')
}

func writeBreakStatement(state *RenderState) {
	state.out.WriteString(state.indent)
	state.out.WriteString("break\n")
}

func writeCallStatement(state *RenderState, node *CallStatement) {
	state.out.WriteString(state.indent)
	writeNode(state, node.Expression)
	state.out.WriteString(getEnding(state, node))
	state.out.WriteByte('\n')
}

// jsTrimIsEmpty is `text.trim() === ""` with JavaScript's definition of whitespace.
func jsTrimIsEmpty(text string) bool {
	for _, r := range text {
		if !unicode.IsSpace(r) && r != 0xFEFF {
			return false
		}
	}
	return true
}

func writeComment(state *RenderState, node *Comment) {
	if strings.IndexByte(node.Text, '\n') < 0 {
		state.out.WriteString(state.indent)
		state.out.WriteString("--")
		state.out.WriteString(node.Text)
		state.out.WriteByte('\n')
		return
	}
	lines := strings.Split(node.Text, "\n")
	eqStr := getSafeBracketEquals(node.Text)
	state.out.WriteString(state.indent)
	state.out.WriteString("--[")
	state.out.WriteString(eqStr)
	state.out.WriteString("[\n")
	// indenting a blank line would only add trailing whitespace
	state.pushIndent()
	for _, line := range lines {
		if jsTrimIsEmpty(line) {
			state.out.WriteByte('\n')
		} else {
			state.out.WriteString(state.indent)
			state.out.WriteString(line)
			state.out.WriteByte('\n')
		}
	}
	state.popIndent()
	state.out.WriteString(state.indent)
	state.out.WriteByte(']')
	state.out.WriteString(eqStr)
	state.out.WriteString("]\n")
}

func writeContinueStatement(state *RenderState) {
	state.out.WriteString(state.indent)
	state.out.WriteString("continue\n")
}

func writeBlock(state *RenderState, statements *List) {
	state.pushIndent()
	writeStatements(state, statements)
	state.popIndent()
}

func writeDoStatement(state *RenderState, node *DoStatement) {
	state.out.WriteString(state.indent)
	state.out.WriteString("do\n")
	writeBlock(state, node.Statements)
	state.out.WriteString(state.indent)
	state.out.WriteString("end\n")
}

func writeForStatement(state *RenderState, node *ForStatement) {
	state.out.WriteString(state.indent)
	state.out.WriteString("for ")
	if node.Ids.IsEmpty() {
		state.out.WriteByte('_')
	} else {
		writeSeparatedNodes(state, node.Ids)
	}
	state.out.WriteString(" in ")
	writeNode(state, node.Expression)
	state.out.WriteString(" do\n")
	writeBlock(state, node.Statements)
	state.out.WriteString(state.indent)
	state.out.WriteString("end\n")
}

func writeFunctionDeclaration(state *RenderState, node *FunctionDeclaration) {
	if node.Localize {
		Assert(IsAnyIdentifier(node.Name), "local function cannot be a property")
	}
	state.out.WriteString(state.indent)
	if node.Localize {
		state.out.WriteString("local ")
	}
	state.out.WriteString("function ")
	writeNode(state, node.Name)
	state.out.WriteByte('(')
	writeParameters(state, node.Parameters, node.HasDotDotDot)
	state.out.WriteString(")\n")
	writeBlock(state, node.Statements)
	state.out.WriteString(state.indent)
	state.out.WriteString("end\n")
}

func writeIfStatement(state *RenderState, node *IfStatement) {
	state.out.WriteString(state.indent)
	state.out.WriteString("if ")
	writeNode(state, node.Condition)
	state.out.WriteString(" then\n")
	writeBlock(state, node.Statements)

	currentElseBody := node.ElseBody
	for {
		elseIf, ok := currentElseBody.(*IfStatement)
		if !ok {
			break
		}
		state.out.WriteString(state.indent)
		state.out.WriteString("elseif ")
		writeNode(state, elseIf.Condition)
		state.out.WriteString(" then\n")
		writeBlock(state, elseIf.Statements)
		currentElseBody = elseIf.ElseBody
	}

	if statements, ok := currentElseBody.(*List); ok && statements != nil && statements.IsNonEmpty() {
		state.out.WriteString(state.indent)
		state.out.WriteString("else\n")
		writeBlock(state, statements)
	}

	state.out.WriteString(state.indent)
	state.out.WriteString("end\n")
}

func writeMethodDeclaration(state *RenderState, node *MethodDeclaration) {
	state.out.WriteString(state.indent)
	state.out.WriteString("function ")
	writeNode(state, node.Expression)
	state.out.WriteByte(':')
	state.out.WriteString(node.Name)
	state.out.WriteByte('(')
	writeParameters(state, node.Parameters, node.HasDotDotDot)
	state.out.WriteString(")\n")
	writeBlock(state, node.Statements)
	state.out.WriteString(state.indent)
	state.out.WriteString("end\n")
}

func writeNumericForStatement(state *RenderState, node *NumericForStatement) {
	state.out.WriteString(state.indent)
	state.out.WriteString("for ")
	writeNode(state, node.Id)
	state.out.WriteString(" = ")
	writeNode(state, node.Start)
	state.out.WriteString(", ")
	writeNode(state, node.End)

	// step of 1 can be omitted
	if node.Step != nil {
		step, isNumber := node.Step.(*NumberLiteral)
		if !isNumber || jsnum.FromString(step.Value) != 1 {
			state.out.WriteString(", ")
			writeNode(state, node.Step)
		}
	}

	state.out.WriteString(" do\n")
	writeBlock(state, node.Statements)
	state.out.WriteString(state.indent)
	state.out.WriteString("end\n")
}

func writeRepeatStatement(state *RenderState, node *RepeatStatement) {
	state.out.WriteString(state.indent)
	state.out.WriteString("repeat\n")
	writeBlock(state, node.Statements)
	state.out.WriteString(state.indent)
	state.out.WriteString("until ")
	writeNode(state, node.Condition)
	state.out.WriteByte('\n')
}

func writeReturnStatement(state *RenderState, node *ReturnStatement) {
	state.out.WriteString(state.indent)
	state.out.WriteString("return ")
	if l, ok := node.Expression.(*List); ok {
		writeSeparatedNodes(state, l)
	} else {
		writeNode(state, node.Expression.(Node))
	}
	state.out.WriteByte('\n')
}

func writeVariableDeclaration(state *RenderState, node *VariableDeclaration) {
	state.out.WriteString(state.indent)
	state.out.WriteString("local ")
	writeListOrNode(state, node.Left)
	if node.Right != nil {
		state.out.WriteString(" = ")
		writeListOrNode(state, node.Right)
	}
	state.out.WriteString(getEnding(state, node))
	state.out.WriteByte('\n')
}

func writeWhileStatement(state *RenderState, node *WhileStatement) {
	state.out.WriteString(state.indent)
	state.out.WriteString("while ")
	writeNode(state, node.Condition)
	state.out.WriteString(" do\n")
	writeBlock(state, node.Statements)
	state.out.WriteString(state.indent)
	state.out.WriteString("end\n")
}
