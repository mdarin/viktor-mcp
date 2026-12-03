package mmu

import (
	"context"
	"strings"
	"testing"
)

// prefetchSetup wires the full stack: fake tracker graph + fakeStore
// index + SQLite registry.
func prefetchSetup(t *testing.T, adj map[int64]map[string][]int64, limit int) (*Prefetcher, *Store, *fakeStore, *PageRegistry) {
	t.Helper()
	g, _ := graphSetup(t, adj)
	reg, _ := openRegistry(t)
	s, fs := newTestStore(t)
	return NewPrefetcher(reg, s, NewTierOps(s), g, limit), s, fs, reg
}

// seedBlocked seeds the index pages the policy will prefetch.
func seedBlocked(t *testing.T, s *Store, keys ...string) {
	t.Helper()
	seedPagesByKeys(t, s, keys...)
}

func TestPrefetchOnBlockingEdge(t *testing.T) {
	p, s, _, reg := prefetchSetup(t, map[int64]map[string][]int64{
		1: {"blocking": {2}, "subtask": {3}},
		2: {},
		3: {},
	}, 0)
	ctx := context.Background()
	seedBlocked(t, s, "task-2")

	// The session works on task 1: its page is in the working set.
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-1", ReasonFault)

	res, err := p.PrefetchFor(ctx, "ses_1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Triggered || len(res.Decisions) != 1 {
		t.Fatalf("prefetch: %+v", res)
	}
	d := res.Decisions[0]
	if d.PageKey != "task-2" || d.TaskID != 2 {
		t.Fatalf("decision: %+v", d)
	}
	// Why-trace names the whole chain: blocking + correspondence + tier.
	for _, want := range []string{"blocks 2", "covers task-1", "cold → cached"} {
		if !strings.Contains(d.Why, want) {
			t.Fatalf("why missing %q: %q", want, d.Why)
		}
	}
	// The page is cached now.
	pages, err := s.GetPages(ctx, Filter{Keys: []string{"task-2"}}, 1)
	if err != nil || len(pages) != 1 || pages[0].Tier != TierCached {
		t.Fatalf("tier after prefetch: %+v (%v)", pages, err)
	}
	// And the working set grew with the prefetch reason.
	entries, _ := reg.WorkingSet(ctx, "ses_1")
	var found bool
	for _, e := range entries {
		if e.PageKey == "task-2" && e.Reason == ReasonPrefetch {
			found = true
		}
	}
	if !found {
		t.Fatalf("prefetch page missing from working set: %+v", entries)
	}
}

func TestPrefetchNoRelationsNoChanges(t *testing.T) {
	p, s, fs, reg := prefetchSetup(t, map[int64]map[string][]int64{
		1: {"subtask": {3}}, // subtasks only — nothing is blocked
		3: {},
	}, 0)
	ctx := context.Background()
	seedBlocked(t, s, "task-3")
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-1", ReasonFault)
	before := len(fs.calls)

	res, err := p.PrefetchFor(ctx, "ses_1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Triggered || len(res.Decisions) != 0 {
		t.Fatalf("no-relation run must be a no-op: %+v", res)
	}
	if len(fs.calls) != before {
		t.Fatalf("index touched on a no-op: %v", fs.calls)
	}

	// Relations exist, but the working set covers nothing of the graph:
	// still a no-op (presumption check).
	adj := map[int64]map[string][]int64{1: {"blocking": {2}}, 2: {}}
	p2, s2, _, reg2 := prefetchSetup(t, adj, 0)
	seedBlocked(t, s2, "task-2")
	_ = reg2.AddToWorkingSet(ctx, "ses_9", "task-777", ReasonFault) // unrelated
	res, err = p2.PrefetchFor(ctx, "ses_9", 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Triggered || len(res.Decisions) != 0 {
		t.Fatalf("uncovered graph must not prefetch: %+v", res)
	}
	pages, _ := s2.GetPages(ctx, Filter{Keys: []string{"task-2"}}, 1)
	if pages[0].Tier != TierCold {
		t.Fatalf("tier changed without trigger: %+v", pages[0])
	}
}

func TestPrefetchRespectsLimitAndSkipsWarm(t *testing.T) {
	// Task 1 blocks 2,3,4; limit 2 → exactly 2 promotions, in id order.
	p, s, _, reg := prefetchSetup(t, map[int64]map[string][]int64{
		1: {"blocking": {2, 3, 4}},
		2: {}, 3: {}, 4: {},
	}, 2)
	ctx := context.Background()
	seedBlocked(t, s, "task-2", "task-3", "task-4")
	// task-3 is already cached: warm, skipped (but the limit applies to
	// decisions, so 2 and 4 fit).
	if err := s.UpsertPages(ctx, [][]float32{make([]float32, 8)}, page("task-3", TierCached)); err != nil {
		t.Fatal(err)
	}
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-1", ReasonManual)

	res, err := p.PrefetchFor(ctx, "ses_1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Triggered || len(res.Decisions) != 2 || res.AlreadyWarm != 1 {
		t.Fatalf("prefetch: %+v", res)
	}
	if res.Decisions[0].PageKey != "task-2" || res.Decisions[1].PageKey != "task-4" {
		t.Fatalf("order: %+v", res.Decisions)
	}
	// Re-run: everything warm now — no new decisions (idempotent).
	res, err = p.PrefetchFor(ctx, "ses_1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Decisions) != 0 || res.AlreadyWarm != 3 {
		t.Fatalf("re-run must be all-warm: %+v", res)
	}
}

func TestPrefetchAbsentPagesCounted(t *testing.T) {
	p, s, _, reg := prefetchSetup(t, map[int64]map[string][]int64{
		1: {"blocking": {2, 3}}, // task-3 never materialized in the index
		2: {}, 3: {},
	}, 0)
	ctx := context.Background()
	seedBlocked(t, s, "task-2")
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-1", ReasonFault)

	res, err := p.PrefetchFor(ctx, "ses_1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Decisions) != 1 || res.Absent != 1 {
		t.Fatalf("prefetch: %+v", res)
	}
}

func TestPrefetchDegrade(t *testing.T) {
	p, s, _, _ := prefetchSetup(t, map[int64]map[string][]int64{
		1: {"blocking": {2}}, 2: {},
	}, 0)
	ctx := context.Background()
	var nilP *Prefetcher
	if _, err := nilP.PrefetchFor(ctx, "s", 1); err == nil {
		t.Fatal("nil prefetcher must fail")
	}
	s.cfg.QdrantURL = ""
	if _, err := p.PrefetchFor(ctx, "s", 1); err != nil {
		// Graph build happens first; with an unconfigured store the
		// correspondence check still reads the registry — the run
		// degrades, not errors.
		t.Fatalf("degrade: %v", err)
	}
}
