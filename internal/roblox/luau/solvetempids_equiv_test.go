package luau

import (
	"maps"
	"math/rand"
	"testing"
)

// oldSolveTempIds is SolveTempIds before the nextTry cache, kept to check that the cache changes no name.

type oldScope struct {
	ids     map[string]bool
	lastTry map[string]int
	parent  *oldScope
}

func oldCreateScope(parent *oldScope) *oldScope {
	return &oldScope{parent: parent}
}

func oldScopeHasId(s *oldScope, id string) bool {
	for ; s != nil; s = s.parent {
		if s.ids != nil && s.ids[id] {
			return true
		}
	}
	return false
}

// oldSolveTempIds assigns a name to every TemporaryIdentifier in ast (a *List or a Node) that does not
// collide with the identifiers declared in its scope, and records it in state.SeenTempNodes.
func oldSolveTempIds(state *RenderState, ast ListOrNode) {
	var tempIdsToProcess []*TemporaryIdentifier
	var nodesToScopes map[*TemporaryIdentifier]*oldScope

	scopeStack := []*oldScope{oldCreateScope(nil)}

	peekScopeStack := func() *oldScope {
		Assert(len(scopeStack) > 0)
		return scopeStack[len(scopeStack)-1]
	}
	pushScopeStack := func() {
		scopeStack = append(scopeStack, oldCreateScope(peekScopeStack()))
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
					nodesToScopes = map[*TemporaryIdentifier]*oldScope{}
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

			input := "_" + tempId.Name
			i := 1
			if s.lastTry != nil {
				if prev, ok := s.lastTry[input]; ok {
					i = prev
				}
			}
			for oldScopeHasId(s, input) {
				input = "_" + tempId.Name + separator + itoa(i)
				i++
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

// TestSolveEquivalence compares SolveTempIds with oldSolveTempIds on random nested scopes: sibling blocks,
// functions and parents that take more names after a child block, with base names that are other names'
// suffixed forms ("exp" and "exp_1") so that searches start from suffixes other than 1.
func TestSolveEquivalence(t *testing.T) {
	t.Parallel()
	names := []string{"", "exp", "exp_1", "exp_2", "item", "item_1", "1"}
	ids := []string{"_exp", "_exp_1", "_exp_3", "_item_1", "_item_2", "_", "_2", "_exp_1_1", "x"}
	for seed := range 20000 {
		r := rand.New(rand.NewSource(int64(seed)))
		var stmts func(depth int) *List
		stmts = func(depth int) *List {
			l := MakeList()
			for range 1 + r.Intn(7) {
				switch k := r.Intn(8); {
				case k < 4:
					l.Push(Create(&VariableDeclaration{Left: TempId(names[r.Intn(len(names))]), Right: Nil()}))
				case k == 4:
					l.Push(Create(&VariableDeclaration{Left: Id(ids[r.Intn(len(ids))]), Right: Nil()}))
				case depth == 0:
					// the innermost lists hold no nested statements
				case k == 5:
					l.Push(Create(&DoStatement{Statements: stmts(depth - 1)}))
				case k == 6:
					l.Push(Create(&IfStatement{Condition: Nil(), Statements: stmts(depth - 1), ElseBody: stmts(depth - 1)}))
				default:
					l.Push(Create(&VariableDeclaration{Left: TempId("fn"), Right: Create(&FunctionExpression{Parameters: MakeList(TempId("exp"), Id(ids[r.Intn(len(ids))])), Statements: stmts(depth - 1)})}))
				}
			}
			return l
		}
		ast := stmts(4)
		a, b := NewRenderState(), NewRenderState()
		oldSolveTempIds(a, ast)
		SolveTempIds(b, ast)
		if !maps.Equal(a.SeenTempNodes, b.SeenTempNodes) {
			t.Fatalf("seed %d differs", seed)
		}
	}
}

func TestSolveTempIdsNames(t *testing.T) {
	t.Parallel()
	decl := func(left Node) Node { return Create(&VariableDeclaration{Left: left, Right: Nil()}) }
	temp := func() *TemporaryIdentifier { return TempId("exp") }

	// a long run in one scope counts up without retrying, around names the user took
	var run []Node
	var temps []*TemporaryIdentifier
	run = append(run, decl(Id("_exp_2")))
	for range 6 {
		id := temp()
		temps = append(temps, id)
		run = append(run, decl(id))
	}
	state := NewRenderState()
	SolveTempIds(state, MakeList(run...))
	want := []string{"_exp", "_exp_1", "_exp_3", "_exp_4", "_exp_5", "_exp_6"}
	for i, id := range temps {
		if got := state.SeenTempNodes[id.Id]; got != want[i] {
			t.Errorf("run %d: got %s, want %s", i, got, want[i])
		}
	}

	// a child block's names don't reach its parent or a sibling block; the parent's names reach both
	p1, c1, c2, p2, s1 := temp(), temp(), temp(), temp(), temp()
	ast := MakeList(
		decl(p1),
		Create(&DoStatement{Statements: MakeList(decl(c1), decl(c2))}),
		decl(p2),
		Create(&DoStatement{Statements: MakeList(decl(s1))}),
	)
	state = NewRenderState()
	SolveTempIds(state, ast)
	for _, c := range []struct {
		id   *TemporaryIdentifier
		want string
	}{{p1, "_exp"}, {c1, "_exp_1"}, {c2, "_exp_2"}, {p2, "_exp_1"}, {s1, "_exp_2"}} {
		if got := state.SeenTempNodes[c.id.Id]; got != c.want {
			t.Errorf("scopes: got %s, want %s", got, c.want)
		}
	}
}
