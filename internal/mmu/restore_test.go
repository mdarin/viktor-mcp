package mmu

import (
	"context"
	"testing"
)

func restoreSetup(t *testing.T) (*SessionRestorer, *Store, *fakeStore, *PageRegistry, string) {
	t.Helper()
	reg, path := openRegistry(t)
	s, fs := newTestStore(t)
	return NewSessionRestorer(reg, s, NewTierOps(s), nil), s, fs, reg, path
}

func seedPagesByKeys(t *testing.T, s *Store, keys ...string) {
	t.Helper()
	vecs := make([][]float32, len(keys))
	pages := make([]Page, len(keys))
	for i, k := range keys {
		vecs[i] = make([]float32, 8)
		pages[i] = page(k, TierCold)
	}
	if err := s.UpsertPages(context.Background(), vecs, pages...); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreSessionReplaysWorkingSet(t *testing.T) {
	r, s, _, reg, _ := restoreSetup(t)
	ctx := context.Background()
	seedPagesByKeys(t, s, "task-44", "task-45", "tool-a1")

	// Build the working set: two regular pages, one pinned.
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-45", ReasonManual)
	_ = reg.AddToWorkingSet(ctx, "ses_1", "tool-a1", ReasonPin)

	res, err := r.RestoreSession(ctx, "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restored) != 3 || len(res.Missing) != 0 {
		t.Fatalf("restore: %+v", res)
	}

	// Tiers: pin-reason page pinned, the rest cached.
	pages, err := s.GetPages(ctx, Filter{Tier: TierPinned}, 10)
	if err != nil || len(pages) != 1 || pages[0].Key != "tool-a1" {
		t.Fatalf("pinned after restore: %d pages (%v)", len(pages), err)
	}
	pages, err = s.GetPages(ctx, Filter{Tier: TierCached}, 10)
	if err != nil || len(pages) != 2 {
		t.Fatalf("cached after restore: %d pages (%v)", len(pages), err)
	}

	// Registry states follow the restore.
	row, _ := reg.accessRow(ctx, "ses_1", "tool-a1")
	if row.State != StatePinned {
		t.Fatalf("pinned page state: %+v", row)
	}
	row, _ = reg.accessRow(ctx, "ses_1", "task-44")
	if row.State != StateRequested {
		t.Fatalf("cached page state: %+v", row)
	}

	// Restore metrics journaled.
	stats, _ := reg.WorkingSetStats(ctx, "ses_1", 0)
	var restored, missing int64
	for _, st := range stats {
		switch st.Metric {
		case MetricRestoreRestored:
			restored = st.Value
		case MetricRestoreMissing:
			missing = st.Value
		}
	}
	if restored != 3 || missing != 0 {
		t.Fatalf("metrics: restored=%d missing=%d", restored, missing)
	}
}

func TestRestoreSessionSkipsStalePages(t *testing.T) {
	r, s, _, reg, _ := restoreSetup(t)
	ctx := context.Background()
	seedPagesByKeys(t, s, "task-44") // task-45 will be missing from the index

	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-45", ReasonManual)

	res, err := r.RestoreSession(ctx, "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restored) != 1 || res.Restored[0] != "task-44" {
		t.Fatalf("restored: %+v", res)
	}
	if len(res.Missing) != 1 || res.Missing[0] != "task-45" {
		t.Fatalf("missing: %+v", res)
	}
	// Stale pages leave the working set decision to the owner; they are
	// journaled, not silently dropped.
	stats, _ := reg.WorkingSetStats(ctx, "ses_1", 0)
	var missing int64
	for _, st := range stats {
		if st.Metric == MetricRestoreMissing {
			missing = st.Value
		}
	}
	if missing != 1 {
		t.Fatalf("missing metric: %d", missing)
	}
	// The stale page keeps its working-set row (the vitrine still shows
	// the intent); only residency was not restored.
	entries, _ := reg.WorkingSet(ctx, "ses_1")
	if len(entries) != 2 {
		t.Fatalf("working set rows: %d, want 2", len(entries))
	}
}

func TestRestoreSessionSurvivesRestart(t *testing.T) {
	_, s, _, reg, path := restoreSetup(t)
	ctx := context.Background()
	seedPagesByKeys(t, s, "task-44", "tool-a1")
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	_ = reg.AddToWorkingSet(ctx, "ses_1", "tool-a1", ReasonPin)

	// "Restart": close and reopen the registry — the store (Qdrant) is
	// external and unaffected.
	if err := reg.Close(); err != nil {
		t.Fatal(err)
	}
	reg2, err := OpenPageRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reg2.Close() }()

	r2 := NewSessionRestorer(reg2, s, NewTierOps(s), nil)
	res, err := r2.RestoreSession(ctx, "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restored) != 2 || len(res.Missing) != 0 {
		t.Fatalf("restore after restart: %+v", res)
	}
	pages, err := s.GetPages(ctx, Filter{Tier: TierPinned}, 10)
	if err != nil || len(pages) != 1 || pages[0].Key != "tool-a1" {
		t.Fatalf("pin restored after restart: %d (%v)", len(pages), err)
	}
}

func TestRestoreSessionDegradesWithoutStore(t *testing.T) {
	r, s, fs, reg, _ := restoreSetup(t)
	ctx := context.Background()
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	// Unconfigured store degrades to an empty result, not an error…
	s.cfg.QdrantURL = ""
	res, err := r.RestoreSession(ctx, "ses_1")
	if err != nil {
		t.Fatalf("degrade: %v", err)
	}
	if len(res.Restored) != 0 || len(res.Missing) != 0 {
		t.Fatalf("degraded restore: %+v", res)
	}
	// …and a broken backend surfaces as an error (caller decides).
	s.cfg.QdrantURL = "fake://qdrant"
	fs.failOn = "ScrollByFilter"
	if _, err := r.RestoreSession(ctx, "ses_1"); err == nil {
		t.Fatal("broken backend must surface")
	}
	var nilR *SessionRestorer
	if _, err := nilR.RestoreSession(ctx, "s"); err == nil {
		t.Fatal("nil restorer must fail")
	}
	empty := NewSessionRestorer(reg, s, NewTierOps(s), nil)
	res2, err := empty.RestoreSession(ctx, "ses_unknown")
	if err != nil || len(res2.Restored) != 0 || len(res2.Missing) != 0 {
		t.Fatalf("unknown session: %+v (%v)", res2, err)
	}
}
