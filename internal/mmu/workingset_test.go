package mmu

import (
	"context"
	"testing"
)

func TestWorkingSetCRUDAndSize(t *testing.T) {
	r, _ := openRegistry(t)
	ctx := context.Background()

	if n, err := r.WorkingSetSize(ctx, "ses_1"); err != nil || n != 0 {
		t.Fatalf("empty set: %d (%v)", n, err)
	}

	// Add three pages with distinct reasons.
	for _, e := range [][2]string{
		{"task-44", ReasonFault},
		{"task-45", ReasonManual},
		{"tool-a1", ReasonPin},
	} {
		if err := r.AddToWorkingSet(ctx, "ses_1", e[0], e[1]); err != nil {
			t.Fatalf("add %s: %v", e[0], err)
		}
	}
	if n, _ := r.WorkingSetSize(ctx, "ses_1"); n != 3 {
		t.Fatalf("size: %d, want 3", n)
	}
	got, err := r.WorkingSet(ctx, "ses_1")
	if err != nil || len(got) != 3 {
		t.Fatalf("list: %d entries (%v)", len(got), err)
	}
	// Newest first.
	if got[0].PageKey != "tool-a1" || got[0].Reason != ReasonPin {
		t.Fatalf("order/reason: %+v", got[0])
	}
	if got[2].AddedAt == "" {
		t.Fatal("added_at must be set")
	}

	// Re-add with a new reason: membership time is stable, reason updates.
	first := got[2].AddedAt
	if err := r.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonManual); err != nil {
		t.Fatal(err)
	}
	got, _ = r.WorkingSet(ctx, "ses_1")
	if n, _ := r.WorkingSetSize(ctx, "ses_1"); n != 3 {
		t.Fatalf("re-add must not duplicate: %d", n)
	}
	for _, e := range got {
		if e.PageKey == "task-44" {
			if e.Reason != ReasonManual {
				t.Fatalf("reason not updated: %+v", e)
			}
			if e.AddedAt != first {
				t.Fatalf("added_at drifted: %s → %s", first, e.AddedAt)
			}
		}
	}

	// Remove: size drops, page gone.
	if err := r.RemoveFromWorkingSet(ctx, "ses_1", "task-44"); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.WorkingSetSize(ctx, "ses_1"); n != 2 {
		t.Fatalf("size after remove: %d", n)
	}
	// Removing an unknown page is a no-op.
	if err := r.RemoveFromWorkingSet(ctx, "ses_1", "task-999"); err != nil {
		t.Fatalf("unknown remove: %v", err)
	}
}

func TestWorkingSetSessionIsolation(t *testing.T) {
	r, _ := openRegistry(t)
	ctx := context.Background()
	_ = r.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	_ = r.AddToWorkingSet(ctx, "ses_2", "task-45", ReasonFault)

	got, err := r.WorkingSet(ctx, "ses_1")
	if err != nil || len(got) != 1 || got[0].PageKey != "task-44" {
		t.Fatalf("isolation leak: %+v (%v)", got, err)
	}
	if n, _ := r.WorkingSetSize(ctx, "ses_2"); n != 1 {
		t.Fatalf("size ses_2: %d", n)
	}
}

func TestWorkingSetLinksRegistry(t *testing.T) {
	r, _ := openRegistry(t)
	ctx := context.Background()

	// Unknown page: seeded into the registry as requested.
	if err := r.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonManual); err != nil {
		t.Fatal(err)
	}
	row, err := r.accessRow(ctx, "ses_1", "task-44")
	if err != nil || row == nil || row.State != StateRequested {
		t.Fatalf("registry seed: %+v (%v)", row, err)
	}

	// Pinned page: the working set must not downgrade its state.
	if err := r.RecordPageAccess(ctx, "ses_1", "task-45", string(StatePinned), "task_get"); err != nil {
		t.Fatal(err)
	}
	if err := r.AddToWorkingSet(ctx, "ses_1", "task-45", ReasonPin); err != nil {
		t.Fatal(err)
	}
	row, _ = r.accessRow(ctx, "ses_1", "task-45")
	if row.State != StatePinned || row.Accesses != 1 {
		t.Fatalf("pinned state clobbered: %+v", row)
	}
}

func TestWorkingSetSizeMetricJournaled(t *testing.T) {
	r, path := openRegistry(t)
	ctx := context.Background()

	_ = r.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	_ = r.AddToWorkingSet(ctx, "ses_1", "task-45", ReasonFault)
	_ = r.RemoveFromWorkingSet(ctx, "ses_1", "task-44")

	stats, err := r.WorkingSetStats(ctx, "ses_1", 0)
	if err != nil || len(stats) != 3 {
		t.Fatalf("stats: %d rows (%v)", len(stats), err)
	}
	// Newest first: values trace the size after each mutation.
	want := []int64{1, 2, 1}
	for i, s := range stats {
		if s.Metric != MetricWorkingSetSize || s.Value != want[i] {
			t.Fatalf("stat[%d] = %+v, want value %d", i, s, want[i])
		}
		if s.CreatedAt == "" {
			t.Fatal("stat must carry created_at")
		}
	}

	// The metric journal survives restarts like the rest of the ledger.
	_ = r.Close()
	r2, err := OpenPageRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Close() }()
	stats, err = r2.WorkingSetStats(ctx, "ses_1", 0)
	if err != nil || len(stats) != 3 {
		t.Fatalf("stats after restart: %d rows (%v)", len(stats), err)
	}
}

func TestWorkingSetClearAndTeardown(t *testing.T) {
	r, _ := openRegistry(t)
	ctx := context.Background()
	_ = r.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	_ = r.AddToWorkingSet(ctx, "ses_1", "task-45", ReasonManual)

	if err := r.ClearWorkingSet(ctx, "ses_1"); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.WorkingSetSize(ctx, "ses_1"); n != 0 {
		t.Fatalf("clear: %d left", n)
	}
	// History outlives the set: clear also snapshots the size.
	stats, _ := r.WorkingSetStats(ctx, "ses_1", 0)
	if len(stats) != 3 || stats[0].Value != 0 {
		t.Fatalf("clear must journal size 0: %+v", stats)
	}

	// DeleteSession clears the working set too, keeps the journals.
	_ = r.AddToWorkingSet(ctx, "ses_2", "task-46", ReasonFault)
	_ = r.RemoveFromWorkingSet(ctx, "ses_2", "task-46")
	if err := r.DeleteSession(ctx, "ses_2"); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.WorkingSetSize(ctx, "ses_2"); n != 0 {
		t.Fatalf("teardown left working set: %d", n)
	}
	if _, err := r.WorkingSetStats(ctx, "ses_2", 0); err != nil {
		t.Fatalf("teardown must keep stats: %v", err)
	}
	d := NewFaultDetector(r)
	if n, _ := d.CountFaults(ctx, "ses_2"); n != 0 {
		t.Fatalf("unexpected faults: %d", n)
	}
}

func TestWorkingSetValidation(t *testing.T) {
	r, _ := openRegistry(t)
	ctx := context.Background()
	if err := r.AddToWorkingSet(ctx, "ses_1", "task-44", "because"); err == nil {
		t.Fatal("unknown reason must fail")
	}
	if err := r.AddToWorkingSet(ctx, "", "task-44", ReasonFault); err == nil {
		t.Fatal("empty session must fail")
	}
	if err := r.AddToWorkingSet(ctx, "ses_1", "", ReasonFault); err == nil {
		t.Fatal("empty page must fail")
	}
	if err := r.RemoveFromWorkingSet(ctx, "", "task-44"); err == nil {
		t.Fatal("empty session remove must fail")
	}
	var nilR *PageRegistry
	if _, err := nilR.WorkingSet(ctx, "s"); err == nil {
		t.Fatal("closed registry must fail")
	}
	if err := r.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault); err != nil {
		t.Fatalf("happy path broken: %v", err)
	}
}
