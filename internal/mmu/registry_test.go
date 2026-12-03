package mmu

import (
	"context"
	"path/filepath"
	"testing"
)

func openRegistry(t *testing.T) (*PageRegistry, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mmu", "test.db")
	r, err := OpenPageRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, path
}

func TestRecordAccessAndList(t *testing.T) {
	r, _ := openRegistry(t)
	ctx := context.Background()
	if err := r.RecordPageAccess(ctx, "ses_1", "task-44", string(StateRequested), "task_get"); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordPageAccess(ctx, "ses_1", "task-44", string(StatePinned), "task_get"); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordPageAccess(ctx, "ses_1", "tool-a1", string(StateRequested), "memory_search"); err != nil {
		t.Fatal(err)
	}
	got, err := r.ListBySession(ctx, "ses_1")
	if err != nil || len(got) != 2 {
		t.Fatalf("list: %d rows (%v)", len(got), err)
	}
	// Most recently accessed first: tool-a1 (second write) heads the list.
	if got[0].PageKey != "tool-a1" {
		t.Fatalf("order: first row %s", got[0].PageKey)
	}
	row := got[1]
	if row.State != StatePinned || row.Accesses != 2 || row.Tool != "task_get" {
		t.Fatalf("upsert row: %+v", row)
	}
	if n, _ := r.CountBySession(ctx, "ses_1"); n != 2 {
		t.Fatalf("count: %d", n)
	}
}

func TestRegistrySessionIsolation(t *testing.T) {
	r, _ := openRegistry(t)
	ctx := context.Background()
	_ = r.RecordPageAccess(ctx, "ses_1", "task-44", string(StateRequested), "task_get")
	_ = r.RecordPageAccess(ctx, "ses_2", "task-45", string(StateRequested), "task_get")

	got, err := r.ListBySession(ctx, "ses_1")
	if err != nil || len(got) != 1 || got[0].SessionID != "ses_1" {
		t.Fatalf("isolation leak: %+v (%v)", got, err)
	}
	if n, _ := r.CountBySession(ctx, "ses_2"); n != 1 {
		t.Fatalf("count ses_2: %d", n)
	}
	if err := r.DeleteSession(ctx, "ses_2"); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.CountBySession(ctx, "ses_2"); n != 0 {
		t.Fatalf("after delete: %d", n)
	}
	if n, _ := r.CountBySession(ctx, "ses_1"); n != 1 {
		t.Fatalf("other session must survive: %d", n)
	}
}

func TestRegistryRestartPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "mmu.db")
	r, err := OpenPageRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := r.RecordPageAccess(ctx, "ses_1", "task-44", string(StateRequested), "task_get"); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen the same file: the state survives the "restart".
	r2, err := OpenPageRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Close() }()
	got, err := r2.ListBySession(ctx, "ses_1")
	if err != nil || len(got) != 1 {
		t.Fatalf("restart: %d rows (%v)", len(got), err)
	}
	if got[0].PageKey != "task-44" || got[0].State != StateRequested {
		t.Fatalf("restart row: %+v", got[0])
	}
}

func TestRegistryValidationAndClosed(t *testing.T) {
	r, _ := openRegistry(t)
	ctx := context.Background()
	if err := r.RecordPageAccess(ctx, "s", "k", "hot", "t"); err == nil {
		t.Fatal("unknown state must fail")
	}
	if err := r.RecordPageAccess(ctx, "", "k", string(StateRequested), "t"); err == nil {
		t.Fatal("empty session must fail")
	}
	if err := r.RecordPageAccess(ctx, "s", "", string(StateRequested), "t"); err == nil {
		t.Fatal("empty page must fail")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.RecordPageAccess(ctx, "s", "k", string(StateRequested), "t"); err == nil {
		t.Fatal("closed registry must fail, not panic")
	}
	// Closed registry methods must not panic.
	if _, err := r.ListBySession(ctx, "s"); err == nil {
		t.Fatal("list on closed registry must error")
	}
	// Close of a nil/closed registry is safe.
	var nilReg *PageRegistry
	if err := nilReg.Close(); err != nil {
		t.Fatal("nil close must be a no-op")
	}
}
