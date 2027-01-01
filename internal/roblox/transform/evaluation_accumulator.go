package transform

// effectsAccumulator is joinEffects of every effects passed to add, built in place. joinEffects copies the
// binding sets on every join, so a suffix joined one element at a time costs n times the size of the
// result; this costs the size of the operands. It also keeps the answers effectsCommute needs about the
// accumulated side (hasExposedBinding and hasWrites) up to date, which are ORs over the operands because
// every field of EvaluationEffects joins by union or OR.
type effectsAccumulator struct {
	// the joined effects; its maps are owned here and never shared
	effects EvaluationEffects
	// whether joinEffects would no longer be NO_EFFECTS: some operand was not NO_EFFECTS
	used bool
	// hasExposedBinding(effects.Reads / effects.Writes, accumulatorWildcards[w])
	readsExposed, writesExposed [2]bool
	// hasWrites(&effects)
	hasWrites bool
}

var accumulatorWildcards = [2]*BindingWildcard{USER_READS, USER_WRITES}

func (s *effectsAccumulator) add(effects *EvaluationEffects) {
	if effects == NO_EFFECTS {
		return
	}
	s.used = true
	note := func(bindings map[Binding]bool, exposed *[2]bool) {
		for key := range bindings {
			for w, wildcard := range accumulatorWildcards {
				exposed[w] = exposed[w] || isExposedBinding(key, wildcard)
			}
		}
	}
	note(effects.Reads, &s.readsExposed)
	note(effects.Writes, &s.writesExposed)
	s.hasWrites = s.hasWrites || hasWrites(effects)
	mergeInto(&s.effects, effects)
}

// intersectsExposed is intersects(a, b), where bExposed[w] is hasExposedBinding(b, accumulatorWildcards[w]).
func intersectsExposed(a map[Binding]bool, b map[Binding]bool, bExposed *[2]bool) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for w, wildcard := range accumulatorWildcards {
		if a[wildcard] && bExposed[w] {
			return true
		}
		if b[wildcard] && hasExposedBinding(a, wildcard) {
			return true
		}
	}
	for key := range a {
		if b[key] {
			return true
		}
	}
	return false
}

// commutesAfter is effectsCommute(a, joined), without walking the joined binding sets.
func (s *effectsAccumulator) commutesAfter(a *EvaluationEffects) bool {
	b := &s.effects
	return !(intersectsExposed(a.Reads, b.Writes, &s.writesExposed) ||
		intersectsExposed(a.Writes, b.Reads, &s.readsExposed) ||
		intersectsExposed(a.Writes, b.Writes, &s.writesExposed) ||
		(a.ReadsHeap && b.WritesHeap) ||
		(a.WritesHeap && (b.ReadsHeap || b.WritesHeap)) ||
		(a.Throws && (b.Throws || s.hasWrites)) ||
		(b.Throws && hasWrites(a)))
}
