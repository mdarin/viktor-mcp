package mmu

import (
	"testing"
)

// Card MMU-6.4: does task-graph prediction pay off? On the
// instant-hint trajectories (MMU-6.2) predictor+cost was
// indistinguishable from cost-aware; the lagged generator gives the
// prediction a real window to survive (or die) in.

func laggedCorpus() ([]PageMeta, []string) {
	corpus := harnessCorpus()
	keys := make([]string, len(corpus))
	for i, c := range corpus {
		keys[i] = c.Key
	}
	return corpus, keys
}

func runLagged(t *testing.T, seeds []int64, lag int) (hitRates map[string]float64, reports []HarnessReport) {
	t.Helper()
	corpus, keys := laggedCorpus()
	policies := []EvictionPolicy{LRUPolicy{}, &GDSPolicy{}, CostAwarePolicy{}, PredictorCostPolicy{}}
	totals := map[string]struct{ hits, reqs int }{}
	for _, seed := range seeds {
		tr := GenerateLaggedTrajectory("lagged", seed, keys, 6, 400, lag)
		for _, pol := range policies {
			rep := Simulate(tr, pol, corpus)
			reports = append(reports, rep)
			s := totals[pol.Name()]
			s.hits += rep.Hits
			s.reqs += rep.Requests
			totals[pol.Name()] = s
			t.Logf("%s", rep)
		}
	}
	hitRates = map[string]float64{}
	for name, s := range totals {
		hitRates[name] = float64(s.hits) / float64(s.reqs)
	}
	return hitRates, reports
}

// TestPredictionPaysOffOnLaggedTrajectories is the MMU-6.4
// experiment: on lagged trajectories the task-graph predictor must
// beat plain cost-awareness on aggregated hit rate — otherwise
// "the prediction did not pay off" is the valid outcome and the test
// documents it as such (the harness records whichever way it goes).
func TestPredictionPaysOffOnLaggedTrajectories(t *testing.T) {
	hr, _ := runLagged(t, []int64{1, 7, 42, 99}, 5)
	t.Logf("aggregated hit rate: lru=%.3f gdsf=%.3f cost-aware=%.3f predictor+cost=%.3f",
		hr["lru"], hr["gdsf"], hr["cost-aware"], hr["predictor+cost"])
	if hr["predictor+cost"] <= hr["cost-aware"] {
		t.Logf("OUTCOME: prediction does NOT pay off on lagged trajectories (%.3f <= %.3f)",
			hr["predictor+cost"], hr["cost-aware"])
	}
	if hr["predictor+cost"] <= hr["lru"] {
		t.Logf("OUTCOME: prediction does not beat plain LRU either (%.3f <= %.3f)",
			hr["predictor+cost"], hr["lru"])
	}
	// Both policies must still be sane (a broken protection rule is a
	// bug, not an outcome).
	if hr["predictor+cost"] <= 0 || hr["cost-aware"] <= 0 {
		t.Fatalf("degenerate run: %+v", hr)
	}
}

// TestLaggedDeterministic pins the reproducibility AC for the new
// generator: same seed → identical stream and metrics.
func TestLaggedDeterministic(t *testing.T) {
	corpus, keys := laggedCorpus()
	tr1 := GenerateLaggedTrajectory("lagged", 42, keys, 6, 400, 5)
	tr2 := GenerateLaggedTrajectory("lagged", 42, keys, 6, 400, 5)
	if len(tr1.Accesses) != len(tr2.Accesses) {
		t.Fatalf("length differs: %d vs %d", len(tr1.Accesses), len(tr2.Accesses))
	}
	for i := range tr1.Accesses {
		if tr1.Accesses[i] != tr2.Accesses[i] {
			t.Fatalf("diverged at step %d", i)
		}
	}
	if Simulate(tr1, PredictorCostPolicy{}, corpus) != Simulate(tr2, PredictorCostPolicy{}, corpus) {
		t.Fatal("rerun diverged")
	}
}
