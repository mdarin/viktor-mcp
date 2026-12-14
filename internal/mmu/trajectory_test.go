package mmu

import (
	"context"
	"path/filepath"
	"testing"
)

func TestPinEpicTargetAndDriftPage(t *testing.T) {
	reg, err := OpenPageRegistry(filepath.Join(t.TempDir(), "mmu.db"))
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	ctx := context.Background()

	if err := reg.PinEpicTarget(ctx, "sess-1", EpicTargetKey(42), "claim_task"); err != nil {
		t.Fatalf("pin target: %v", err)
	}
	// Idempotent: a second pin must not fail.
	if err := reg.PinEpicTarget(ctx, "sess-1", EpicTargetKey(42), "claim_task"); err != nil {
		t.Fatalf("re-pin: %v", err)
	}

	if err := reg.RecordDriftPage(ctx, "sess-1", DriftPageKey("epic", 42), "trajectory_check"); err != nil {
		t.Fatalf("drift page: %v", err)
	}

	pages, err := reg.ListBySession(ctx, "sess-1")
	if err != nil {
		t.Fatalf("list session: %v", err)
	}
	states := map[string]PageState{}
	for _, p := range pages {
		states[p.PageKey] = p.State
	}
	if states["task-42"] != StatePinned {
		t.Fatalf("target page must be pinned: %v", states)
	}
	if states["drift-epic-42"] != StateRequested {
		t.Fatalf("drift page must stay requested (fault-like): %v", states)
	}

	// Session isolation: another session sees nothing.
	if n, err := reg.CountBySession(ctx, "sess-2"); err != nil || n != 0 {
		t.Fatalf("other session must be empty: n=%d err=%v", n, err)
	}
}
