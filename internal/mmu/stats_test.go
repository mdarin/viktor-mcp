package mmu

import (
	"context"
	"testing"
)

func TestPrefetchReportUsefulness(t *testing.T) {
	p, s, _, reg := prefetchSetup(t, map[int64]map[string][]int64{
		1: {"blocking": {2, 3, 4}},
		2: {}, 3: {}, 4: {},
	}, 0)
	ctx := context.Background()
	seedBlocked(t, s, "task-2", "task-3", "task-4")
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-1", ReasonFault)

	// Three prefetches journaled.
	if _, err := p.PrefetchFor(ctx, "ses_1", 1); err != nil {
		t.Fatal(err)
	}
	d := NewFaultDetector(reg)

	// Step 1: agent requests task-3 (prefetched) — useful.
	// Step 2: agent faults on task-9 (never prefetched).
	// Steps 3..12: ten unrelated accesses close every remaining window.
	if _, _, err := d.Observe(ctx, "ses_1", "task-3", "task_get", 1); err != nil {
		t.Fatal(err)
	}
	if err := reg.MarkPageState(ctx, "ses_1", "task-9", StateEvicted); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Observe(ctx, "ses_1", "task-9", "task_get", 1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if _, _, err := d.Observe(ctx, "ses_1", "task-noise", "memory_search", 1); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := reg.PrefetchReport(ctx, "ses_1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 3 || rep.Useful != 1 || rep.Pending != 0 {
		t.Fatalf("report: total=%d useful=%d unused=%d pending=%d",
			rep.Total, rep.Useful, rep.Unused, rep.Pending)
	}
	// task-3: used at step 1; task-2/4: windows closed unused.
	for _, e := range rep.Entries {
		switch e.PageKey {
		case "task-3":
			if !e.Used || e.Steps != 1 {
				t.Fatalf("task-3 entry: %+v", e)
			}
		case "task-2", "task-4":
			if e.Used {
				t.Fatalf("%s must be unused: %+v", e.PageKey, e)
			}
		}
	}
	// Fault counted; contribution = 1/(1+1) = 0.5 — the honest proxy.
	if rep.Faults != 1 {
		t.Fatalf("faults: %d", rep.Faults)
	}
	if rep.HitRateContribution < 0.49 || rep.HitRateContribution > 0.51 {
		t.Fatalf("contribution: %v", rep.HitRateContribution)
	}

	// The same numbers must surface in the status report (AC).
	status, err := reg.StatusReport(ctx, "ses_1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if status["prefetch_useful"] != 1 || status["faults"] != int64(1) ||
		status["prefetch_total"] != 3 || status["supported"] != true {
		t.Fatalf("status report: %+v", status)
	}
	if status["working_set_size"] != int64(4) { // task-1 + 3 prefetches
		t.Fatalf("ws size: %v", status["working_set_size"])
	}
}

func TestPrefetchReportPendingWhenWindowOpen(t *testing.T) {
	p, s, _, reg := prefetchSetup(t, map[int64]map[string][]int64{
		1: {"blocking": {2}},
		2: {},
	}, 0)
	ctx := context.Background()
	seedBlocked(t, s, "task-2")
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-1", ReasonFault)
	if _, err := p.PrefetchFor(ctx, "ses_1", 1); err != nil {
		t.Fatal(err)
	}
	d := NewFaultDetector(reg)
	// Only 2 steps after the prefetch — the k=10 window is still open.
	_, _, _ = d.Observe(ctx, "ses_1", "task-x", "t", 0)
	_, _, _ = d.Observe(ctx, "ses_1", "task-y", "t", 0)

	rep, err := reg.PrefetchReport(ctx, "ses_1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Pending != 1 || rep.Useful != 0 || rep.Unused != 0 {
		t.Fatalf("open window must be pending: %+v", rep)
	}
	// An empty session reports zeros, not an error.
	empty, err := reg.PrefetchReport(ctx, "ses_unknown", 0)
	if err != nil || empty.Total != 0 || empty.HitRateContribution != 0 {
		t.Fatalf("empty: %+v (%v)", empty, err)
	}
}

// prefetchSetup5 is prefetchSetup with the registry path (restart tests).
func prefetchSetup5(t *testing.T, adj map[int64]map[string][]int64, limit int) (*Prefetcher, *Store, *fakeStore, *PageRegistry, string) {
	t.Helper()
	g, _ := graphSetup(t, adj)
	reg, path := openRegistry(t)
	s, fs := newTestStore(t)
	return NewPrefetcher(reg, s, NewTierOps(s), g, limit), s, fs, reg, path
}

func TestPrefetchJournalPersistsRestart(t *testing.T) {
	p, s, _, reg, path := prefetchSetup5(t, map[int64]map[string][]int64{
		1: {"blocking": {2}},
		2: {},
	}, 0)
	ctx := context.Background()
	seedBlocked(t, s, "task-2")
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-1", ReasonFault)
	if _, err := p.PrefetchFor(ctx, "ses_1", 1); err != nil {
		t.Fatal(err)
	}
	_ = reg.Close()

	reg2, err := OpenPageRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reg2.Close() }()
	rep, err := reg2.PrefetchReport(ctx, "ses_1", 10)
	if err != nil || rep.Total != 1 || rep.Pending != 1 {
		t.Fatalf("journal after restart: %+v (%v)", rep, err)
	}
	if rep.Entries[0].PageKey != "task-2" || rep.Entries[0].TaskID != 2 || rep.Entries[0].Why == "" {
		t.Fatalf("entry: %+v", rep.Entries[0])
	}
}
