package mmu

import (
	"strings"
	"testing"
)

// harnessCorpus: 16 pages with MMU-6.1 recovery costs (mixed sources
// and sizes — expensive thought pages next to cheap task pages).
func harnessCorpus() []PageMeta {
	corpus := make([]PageMeta, 0, 16)
	for i := 1; i <= 16; i++ {
		key := TaskKey(int64(i))
		switch {
		case i%4 == 0: // expensive thought-like pages
			corpus = append(corpus, PageMeta{Key: key, Cost: 6.0 * (1 + float64(i*700)/4000)})
		case i%4 == 3: // tool pages
			corpus = append(corpus, PageMeta{Key: key, Cost: 3.0 * (1 + float64(i*700)/4000)})
		default: // task pages
			corpus = append(corpus, PageMeta{Key: key, Cost: 1.0 * (1 + float64(i*700)/4000)})
		}
	}
	return corpus
}

func TestHarnessDeterministicDoubleRun(t *testing.T) {
	// AC: two runs over the same seed produce identical metrics.
	corpus := harnessCorpus()
	keys := make([]string, len(corpus))
	for i, c := range corpus {
		keys[i] = c.Key
	}
	tr1 := GenerateTrajectory("work", 42, keys, 6, 400)
	tr2 := GenerateTrajectory("work", 42, keys, 6, 400)
	if len(tr1.Accesses) != len(tr2.Accesses) {
		t.Fatalf("trajectory length differs: %d vs %d", len(tr1.Accesses), len(tr2.Accesses))
	}
	for i := range tr1.Accesses {
		if tr1.Accesses[i] != tr2.Accesses[i] {
			t.Fatalf("diverged at step %d: %+v vs %+v", i, tr1.Accesses[i], tr2.Accesses[i])
		}
	}
	r1 := Simulate(tr1, LRUPolicy{}, corpus)
	r2 := Simulate(tr2, LRUPolicy{}, corpus)
	if r1 != r2 {
		t.Fatalf("reports differ: %+v vs %+v", r1, r2)
	}
	// Different seed → different stream (the generator is not a
	// constant).
	tr3 := GenerateTrajectory("work", 43, keys, 6, 400)
	same := true
	for i := range tr1.Accesses {
		if tr1.Accesses[i].Key != tr3.Accesses[i].Key {
			same = false
			break
		}
	}
	if same {
		t.Fatal("different seeds produced identical streams")
	}
}

func TestHarnessMetricsSanity(t *testing.T) {
	corpus := harnessCorpus()
	keys := make([]string, len(corpus))
	for i, c := range corpus {
		keys[i] = c.Key
	}
	tr := GenerateTrajectory("work", 7, keys, 6, 500)
	rep := Simulate(tr, LRUPolicy{}, corpus)
	if rep.Requests == 0 || rep.Misses == 0 {
		t.Fatalf("degenerate run: %+v", rep)
	}
	if rep.HitRate <= 0 || rep.HitRate >= 1 {
		t.Fatalf("hit rate out of range: %v", rep.HitRate)
	}
	if rep.AvgMissCost <= 0 {
		t.Fatalf("miss cost not accounted: %v", rep.AvgMissCost)
	}
	if rep.PrefetchTotal == 0 {
		t.Fatalf("generator never prefetched: %+v", rep)
	}
	if rep.PrefetchUseful > rep.PrefetchTotal {
		t.Fatalf("useful > total: %+v", rep)
	}
	// Every hit+miss must equal requests.
	if rep.Hits+rep.Misses != rep.Requests {
		t.Fatalf("accounting: %+v", rep)
	}
}

func TestHarnessCostAwareVsLRU(t *testing.T) {
	// The design policy must be competitive: on these trajectories
	// cost-aware keeps expensive pages longer, so its avg_miss_cost
	// must not exceed LRU's (equal or better is the honest bar; the
	// hit-rate race is reported, not rigged).
	corpus := harnessCorpus()
	keys := make([]string, len(corpus))
	for i, c := range corpus {
		keys[i] = c.Key
	}
	var lruCost, caCost float64
	for _, seed := range []int64{1, 7, 42, 99} {
		tr := GenerateTrajectory("work", seed, keys, 6, 400)
		lru := Simulate(tr, LRUPolicy{}, corpus)
		ca := Simulate(tr, CostAwarePolicy{}, corpus)
		lruCost += lru.AvgMissCost
		caCost += ca.AvgMissCost
		t.Logf("%s", lru.String())
		t.Logf("%s", ca.String())
	}
	if caCost > lruCost+1e-9 {
		t.Fatalf("cost-aware misses are pricier than LRU: %.2f > %.2f", caCost, lruCost)
	}
}

func TestHarnessFormatReportsStable(t *testing.T) {
	corpus := harnessCorpus()
	keys := make([]string, len(corpus))
	for i, c := range corpus {
		keys[i] = c.Key
	}
	tr := GenerateTrajectory("work", 42, keys, 6, 100)
	reps := []HarnessReport{
		Simulate(tr, LRUPolicy{}, corpus),
		Simulate(tr, CostAwarePolicy{}, corpus),
	}
	a := FormatReports(reps)
	reps2 := []HarnessReport{reps[1], reps[0]}
	if a != FormatReports(reps2) {
		t.Fatal("formatting must be order-independent (sorted)")
	}
	if !strings.Contains(a, "| trajectory |") || !strings.Contains(a, "cost-aware") {
		t.Fatalf("table malformed: %s", a)
	}
}
