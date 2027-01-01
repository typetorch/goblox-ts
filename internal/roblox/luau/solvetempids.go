package luau

// Port of LuauRenderer/solveTempIds.ts.

func isFullyScopedNode(node Node) bool {
	return IsForStatement(node) || IsNumericForStatement(node) || IsFunctionLike(node)
}

func isScopeEdge(node Node, head bool) bool {
	edge := func(list *List) *ListNode {
		if head {
			return list.Head
		}
		return list.Tail
	}
	if parent := node.Parent(); parent != nil {
		// is the first statement in a block that creates scope
		if HasStatements(parent) {
			if e := edge(GetStatements(parent)); e != nil && node == e.Value {
				return true
			}
		}

		// non-list elseBody would have the elseBody itself as a parent,
		// which would be a luau.IfStatement and handled above
		if ifStatement, ok := parent.(*IfStatement); ok {
			if elseBody, ok := ifStatement.ElseBody.(*List); ok {
				if e := edge(elseBody); e != nil && node == e.Value {
					return true
				}
			}
		}
	}
	return false
}

func isScopeStart(node Node) bool { return isScopeEdge(node, true) }
func isScopeEnd(node Node) bool   { return isScopeEdge(node, false) }

type scope struct {
	ids     map[string]bool
	lastTry map[string]int
	// next caches, per base name, the suffixes a search from start already found taken: see nextTry
	next   map[string]nextTry
	parent *scope
}

// nextTry records that, seen from the scope that holds it, the base name and base+separator+k for every k
// in [start, i) are taken. ids are only ever added, so this stays true for that scope and every scope
// inside it, and a later search from the same start can resume at i instead of retrying each suffix.
type nextTry struct{ start, i int }

func createScope(parent *scope) *scope {
	return &scope{parent: parent}
}

func scopeHasId(s *scope, id string) bool {
	for ; s != nil; s = s.parent {
		if s.ids != nil && s.ids[id] {
			return true
		}
	}
	return false
}

// SolveTempIds assigns a name to every TemporaryIdentifier in ast (a *List or a Node) that does not
// collide with the identifiers declared in its scope, and records it in state.SeenTempNodes.
func SolveTempIds(state *RenderState, ast ListOrNode) {
	var tempIdsToProcess []*TemporaryIdentifier
	var nodesToScopes map[*TemporaryIdentifier]*scope

	scopeStack := []*scope{createScope(nil)}

	peekScopeStack := func() *scope {
		Assert(len(scopeStack) > 0)
		return scopeStack[len(scopeStack)-1]
	}
	pushScopeStack := func() {
		scopeStack = append(scopeStack, createScope(peekScopeStack()))
	}
	popScopeStack := func() {
		if len(scopeStack) > 0 {
			scopeStack = scopeStack[:len(scopeStack)-1]
		}
	}
	registerId := func(name string) {
		top := peekScopeStack()
		if top.ids == nil {
			top.ids = map[string]bool{name: true}
		} else {
			top.ids[name] = true
		}
	}

	Visit(ast, &Visitor{
		Before: func(node Node) {
			if isFullyScopedNode(node) {
				pushScopeStack()
			}
			if isScopeStart(node) {
				pushScopeStack()
			}

			switch n := node.(type) {
			case *TemporaryIdentifier:
				if nodesToScopes == nil {
					nodesToScopes = map[*TemporaryIdentifier]*scope{}
				}
				nodesToScopes[n] = peekScopeStack()
				tempIdsToProcess = append(tempIdsToProcess, n)
			case *VariableDeclaration:
				if l, ok := n.Left.(*List); ok {
					l.ForEach(func(node Node) {
						if id, isIdentifier := node.(*Identifier); isIdentifier {
							registerId(id.Name)
						}
					})
				} else if id, ok := n.Left.(*Identifier); ok {
					registerId(id.Name)
				}
			default:
				if IsFunctionLike(node) {
					parameters, _ := GetParameters(node)
					parameters.ForEach(func(node Node) {
						if id, ok := node.(*Identifier); ok {
							registerId(id.Name)
						}
					})
				}
			}
		},
		After: func(node Node) {
			if isFullyScopedNode(node) {
				popScopeStack()
			}
			if isScopeEnd(node) {
				popScopeStack()
			}
		},
	})

	if len(tempIdsToProcess) == 0 {
		return
	}
	if state.SeenTempNodes == nil {
		state.SeenTempNodes = make(map[int]string, len(tempIdsToProcess))
	}
	for _, tempId := range tempIdsToProcess {
		if _, seen := state.SeenTempNodes[tempId.Id]; !seen {
			s := nodesToScopes[tempId]
			Assert(s != nil)

			separator := "_"
			if tempId.Name == "" {
				separator = ""
			}

			base := "_" + tempId.Name
			input := base
			start := 1
			if prev, ok := s.lastTry[base]; ok {
				start = prev
			}
			i := start
			// skip the suffixes an earlier search in this scope or an enclosing one found taken; the loop
			// below then tries the same names it would have reached by counting up from start
			for p := s; p != nil; p = p.parent {
				if n, ok := p.next[base]; ok && n.start == start {
					input, i = base+separator+itoa(n.i-1), n.i
					break
				}
			}
			for scopeHasId(s, input) {
				input = base + separator + itoa(i)
				i++
			}
			if i > start {
				if s.next == nil {
					s.next = map[string]nextTry{}
				}
				s.next[base] = nextTry{start, i}
			}
			if s.lastTry == nil {
				s.lastTry = map[string]int{input: i}
			} else {
				s.lastTry[input] = i
			}
			if s.ids == nil {
				s.ids = map[string]bool{input: true}
			} else {
				s.ids[input] = true
			}

			state.SeenTempNodes[tempId.Id] = input
		}
	}
}
