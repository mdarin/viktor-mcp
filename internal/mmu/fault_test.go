package mmu

import (
	"context"
	"testing"
)

func faultSetup(t *testing.T) (*FaultDetector, *PageRegistry) {
	t.Helper()
	r, _ := openRegistry(t)
	return NewFaultDetector(r), r
}

func TestFaultOnReRequestAfterEviction(t *testing.T) {
	d, reg := faultSetup(t)
	ctx := context.Background()

	// First access: warm-up, not a fault.
	_, fault, err := d.Observe(ctx, "ses_1", "task-44", "task_get", 42)
	if err != nil || fault {
		t.Fatalf("first access: fault=%v (%v)", fault, err)
	}

	// Eviction is a transition, not an access: accesses must stay 1.
	if err := reg.MarkPageState(ctx, "ses_1", "task-44", StateEvicted); err != nil {
		t.Fatal(err)
	}
	row, err := reg.accessRow(ctx, "ses_1", "task-44")
	if err != nil || row.Accesses != 1 || row.State != StateEvicted {
		t.Fatalf("after evict: %+v (%v)", row, err)
	}

	// Second request: exactly one fault event with full context.
	ev, fault, err := d.Observe(ctx, "ses_1", "task-44", "task_get", 42)
	if err != nil || !fault {
		t.Fatalf("re-request must fault: %v (%v)", fault, err)
	}
	if ev.PageKey != "task-44" || ev.SessionID != "ses_1" || ev.Tool != "task_get" || ev.ActiveTask != 42 {
		t.Fatalf("fault context: %+v", ev)
	}
	if ev.DetectedAt == "" {
		t.Fatal("fault must carry detected_at")
	}
	if n, _ := d.CountFaults(ctx, "ses_1"); n != 1 {
		t.Fatalf("faults: %d, want exactly 1", n)
	}

	// Repeated requests after the fault: no duplicates (idempotency AC).
	for i := 0; i < 3; i++ {
		if _, fault, err := d.Observe(ctx, "ses_1", "task-44", "task_get", 42); err != nil || fault {
			t.Fatalf("post-fault request %d must not fault: %v (%v)", i, fault, err)
		}
	}
	if n, _ := d.CountFaults(ctx, "ses_1"); n != 1 {
		t.Fatalf("faults after repeats: %d, want 1", n)
	}
}

func TestFaultCycleRepeatable(t *testing.T) {
	d, reg := faultSetup(t)
	ctx := context.Background()
	// Eviction cycles produce one fault each — the dedupe is per cycle,
	// not forever.
	for cycle := 0; cycle < 2; cycle++ {
		_ = reg.RecordPageAccess(ctx, "ses_1", "task-44", string(StateRequested), "task_get")
		_ = reg.MarkPageState(ctx, "ses_1", "task-44", StateEvicted)
		if _, fault, _ := d.Observe(ctx, "ses_1", "task-44", "task_get", 42); !fault {
			t.Fatalf("cycle %d must fault: %v", cycle, fault)
		}
	}
	if n, _ := d.CountFaults(ctx, "ses_1"); n != 2 {
		t.Fatalf("two cycles: %d faults, want 2", n)
	}
}

func TestFaultNoFalsePositives(t *testing.T) {
	d, _ := faultSetup(t)
	ctx := context.Background()
	// Pinned and plain re-requested pages never fault.
	_, _, _ = d.Observe(ctx, "ses_1", "task-44", "task_get", 42)
	_, _, _ = d.Observe(ctx, "ses_1", "task-44", "task_get", 42)
	if n, _ := d.CountFaults(ctx, "ses_1"); n != 0 {
		t.Fatalf("repeated access of resident page faulted: %d", n)
	}
}

func TestFaultJournalIsolatedBySession(t *testing.T) {
	d, reg := faultSetup(t)
	ctx := context.Background()
	_, _, _ = d.Observe(ctx, "ses_1", "task-44", "task_get", 42)
	_ = reg.MarkPageState(ctx, "ses_1", "task-44", StateEvicted)
	_, _, _ = d.Observe(ctx, "ses_1", "task-44", "task_get", 42)
	// Another session touches the same page: no fault, no journal rows.
	if _, fault, err := d.Observe(ctx, "ses_2", "task-44", "task_get", 43); err != nil || fault {
		t.Fatalf("cross-session touch must not fault: %v (%v)", fault, err)
	}
	if n, _ := d.CountFaults(ctx, "ses_2"); n != 0 {
		t.Fatalf("foreign faults leaked: %d", n)
	}
	events, err := d.ListFaults(ctx, "ses_1", 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("journal: %d events (%v)", len(events), err)
	}
}

func TestFaultValidation(t *testing.T) {
	d, _ := faultSetup(t)
	ctx := context.Background()
	if _, _, err := d.Observe(ctx, "", "task-44", "t", 0); err == nil {
		t.Fatal("empty session must fail")
	}
	if _, _, err := d.Observe(ctx, "s", "", "t", 0); err == nil {
		t.Fatal("empty page must fail")
	}
	var nilD *FaultDetector
	if _, _, err := nilD.Observe(ctx, "s", "k", "t", 0); err == nil {
		t.Fatal("detector without registry must fail")
	}
}
