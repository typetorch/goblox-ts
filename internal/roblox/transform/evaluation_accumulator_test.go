package transform

import (
	"maps"
	"math/rand"
	"testing"
)

// TestAccumulatorEquivalence checks effectsAccumulator against the joinEffects / effectsCommute pair it
// replaces in ensureTransformOrder, on random effects: every field of EvaluationEffects (Allocates too, which
// effectsCommute doesn't read), number, compiler and untracked bindings, both wildcards, nil and empty sets,
// shared effects such as UNKNOWN_EFFECTS, and the same operand twice.
func TestAccumulatorEquivalence(t *testing.T) {
	t.Parallel()
	shared := []*EvaluationEffects{NO_EFFECTS, UNKNOWN_EFFECTS, MAY_THROW, READ_HEAP, WRITE_HEAP, ALLOCATION}
	snapshot := make([]EvaluationEffects, len(shared))
	for i, e := range shared {
		snapshot[i] = EvaluationEffects{
			Reads: maps.Clone(e.Reads), Writes: maps.Clone(e.Writes),
			ReadsHeap: e.ReadsHeap, WritesHeap: e.WritesHeap, Throws: e.Throws, Allocates: e.Allocates,
		}
	}
	commuted, blocked := 0, 0
	for seed := range 50000 {
		r := rand.New(rand.NewSource(int64(seed)))
		keys := []Binding{1, 2, 3, USER_READS, USER_WRITES, "untracked", "other"}
		for i := range 4 {
			keys = append(keys, &BindingKey{Captured: i&1 != 0, WrittenByClosure: i&2 != 0})
		}
		p := r.Float64() * 0.4
		set := func() map[Binding]bool {
			if r.Intn(6) == 0 {
				return nil
			}
			m := map[Binding]bool{}
			for _, k := range keys {
				if r.Float64() < p {
					m[k] = true
				}
			}
			return m
		}
		var previous *EvaluationEffects
		gen := func() *EvaluationEffects {
			switch r.Intn(8) {
			case 0:
				return shared[r.Intn(len(shared))]
			case 1:
				if previous != nil {
					return previous
				}
			}
			f := func() bool { return r.Float64() < p }
			previous = &EvaluationEffects{Reads: set(), Writes: set(), ReadsHeap: f(), WritesHeap: f(), Throws: f(), Allocates: f()}
			return previous
		}
		var acc effectsAccumulator
		suffix := NO_EFFECTS
		for range 1 + r.Intn(8) {
			e := gen()
			acc.add(e)
			suffix = joinEffects(e, suffix)
			if acc.used != (suffix != NO_EFFECTS) {
				t.Fatalf("seed %d: used %v, joinEffects %v", seed, acc.used, suffix)
			}
			got := acc.effects
			// maps.Equal treats nil and empty alike, as every reader of these sets does
			if !maps.Equal(got.Reads, suffix.Reads) || !maps.Equal(got.Writes, suffix.Writes) ||
				got.ReadsHeap != suffix.ReadsHeap || got.WritesHeap != suffix.WritesHeap ||
				got.Throws != suffix.Throws || got.Allocates != suffix.Allocates {
				t.Fatalf("seed %d: joined %+v, joinEffects %+v", seed, got, *suffix)
			}
			if acc.hasWrites != hasWrites(suffix) {
				t.Fatalf("seed %d: hasWrites", seed)
			}
			q := gen()
			want := effectsCommute(q, suffix)
			if got := acc.commutesAfter(q); got != want {
				t.Fatalf("seed %d: commutesAfter %v, effectsCommute %v", seed, got, want)
			}
			if want {
				commuted++
			} else {
				blocked++
			}
		}
	}
	for i, e := range shared {
		if !maps.Equal(e.Reads, snapshot[i].Reads) || !maps.Equal(e.Writes, snapshot[i].Writes) {
			t.Fatalf("shared effects %d were mutated", i)
		}
	}
	if commuted == 0 || blocked == 0 {
		t.Fatalf("commuted %d, blocked %d: the test reaches only one answer", commuted, blocked)
	}
}
