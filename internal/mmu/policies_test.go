package mmu

import (
	"fmt"
	"testing"
)

func TestGDSFRespectsFrequencyAndCost(t *testing.T) {
	// Classic GDSF: H = (uses+1)/cost + L, the lowest H leaves —
	// rare-and-expensive pages are the first out (b: 2/6.5 ≈ 0.31),
	// frequent-and-cheap the last (a: 6/1.5 = 4). c (fresh, cheap:
	// 1/1.5 ≈ 0.67) sits between.
	r := []Resident{
		{Key: "a", Cost: 1, Uses: 5, LastUsed: 1},
		{Key: "b", Cost: 6, Uses: 1, LastUsed: 2},
		{Key: "c", Cost: 1, Uses: 0, LastUsed: 3},
	}
	g := &GDSPolicy{}
	if v := g.Victim(r, "x"); v != "b" {
		t.Fatalf("rare+expensive must leave first under GDSF: %s", v)
	}
	// Between a (frequent) and c (fresh cheap): c's H is lower.
	if v := (&GDSPolicy{}).Victim([]Resident{r[0], r[2]}, "x"); v != "c" {
		t.Fatalf("fresh+cheap must leave before frequent: %s", v)
	}
	// Determinism: fresh policy, same input → same victim.
	if v := (&GDSPolicy{}).Victim(r, "x"); v != "b" {
		t.Fatalf("nondeterministic: %s", v)
	}
}

func TestPredictorProtectsPrefetched(t *testing.T) {
	// The prefetched page is older and cheaper, but it is predicted
	// demand — the stale cheap task page leaves instead.
	r := []Resident{
		{Key: "predicted", Cost: 6, LastUsed: 1, Prefetched: true},
		{Key: "stale-cheap", Cost: 1, LastUsed: 1},
		{Key: "recent", Cost: 1, LastUsed: 5},
	}
	p := PredictorCostPolicy{}
	if v := p.Victim(r, "x"); v != "stale-cheap" {
		t.Fatalf("prediction must protect the hint: %s", v)
	}
	// All prefetched: the oldest hint releases (never hangs).
	all := []Resident{
		{Key: "p1", Cost: 3, LastUsed: 2, Prefetched: true},
		{Key: "p2", Cost: 3, LastUsed: 1, Prefetched: true},
	}
	if v := p.Victim(all, "x"); v != "p2" {
		t.Fatalf("oldest hint must release when all predicted: %s", v)
	}
}

// TestAllPoliciesComparableOnHarness is the AC: all three policies
// run on the harness and produce comparable, valid metrics.
func TestAllPoliciesComparableOnHarness(t *testing.T) {
	corpus := harnessCorpus()
	keys := make([]string, len(corpus))
	for i, c := range corpus {
		keys[i] = c.Key
	}
	policies := []EvictionPolicy{LRUPolicy{}, &GDSPolicy{}, CostAwarePolicy{}, PredictorCostPolicy{}}
	var reps []HarnessReport
	for _, seed := range []int64{1, 7, 42, 99} {
		tr := GenerateTrajectory("work", seed, keys, 6, 400)
		for _, pol := range policies {
			rep := Simulate(tr, pol, corpus)
			reps = append(reps, rep)
			if rep.HitRate <= 0 || rep.HitRate >= 1 {
				t.Fatalf("%s hit rate out of range: %+v", pol.Name(), rep)
			}
			if rep.Hits+rep.Misses != rep.Requests {
				t.Fatalf("%s accounting: %+v", pol.Name(), rep)
			}
			if rep.AvgMissCost <= 0 {
				t.Fatalf("%s miss cost unaccounted: %+v", pol.Name(), rep)
			}
			t.Logf("%s", rep)
		}
	}
	// Determinism for the stateful policy too: a rerun reproduces.
	tr := GenerateTrajectory("work", 42, keys, 6, 400)
	g1 := Simulate(tr, &GDSPolicy{}, corpus)
	g2 := Simulate(tr, &GDSPolicy{}, corpus)
	if g1 != g2 {
		t.Fatalf("GDSF rerun diverged: %+v vs %+v", g1, g2)
	}
	fmt.Sprint() // keep fmt for the log format above
}
