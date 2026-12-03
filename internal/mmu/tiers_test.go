package mmu

import (
	"context"
	"errors"
	"testing"
)

func tierTestStore(t *testing.T) (*TierOps, *fakeStore) {
	t.Helper()
	s, fs := newTestStore(t)
	return NewTierOps(s), fs
}

func seedPages(t *testing.T, to *TierOps, pages ...Page) {
	t.Helper()
	vectors := make([][]float32, len(pages))
	for i := range vectors {
		vectors[i] = make([]float32, 8)
	}
	if err := to.s.UpsertPages(context.Background(), vectors, pages...); err != nil {
		t.Fatal(err)
	}
}

func TestPromoteEvictRoundTrip(t *testing.T) {
	to, _ := tierTestStore(t)
	ctx := context.Background()
	seedPages(t, to, page("task-44", TierCold), Page{Key: "tool-a1", TaskID: 45, SessionID: "ses_1", Tier: TierCold, Source: SourceTool})

	if err := to.Promote(ctx, "task-44", TierPinned); err != nil {
		t.Fatal(err)
	}
	got, err := to.s.GetPages(ctx, Filter{Keys: []string{"task-44"}}, 0)
	if err != nil || len(got) != 1 || got[0].Tier != TierPinned {
		t.Fatalf("promote: %+v (%v)", got, err)
	}

	if err := to.Evict(ctx, "task-44"); err != nil {
		t.Fatal(err)
	}
	got, _ = to.s.GetPages(ctx, Filter{Keys: []string{"task-44"}}, 0)
	if got[0].Tier != TierCold {
		t.Fatalf("evict: tier %s, want cold", got[0].Tier)
	}
	// Evicted pages stay in the collection (fault-detection needs them).
	if n, _ := to.s.Count(ctx); n != 2 {
		t.Fatalf("evict must not delete, count = %d", n)
	}
}

func TestPromoteNoopNotCounted(t *testing.T) {
	to, _ := tierTestStore(t)
	ctx := context.Background()
	seedPages(t, to, page("task-44", TierCached))

	if err := to.Promote(ctx, "task-44", TierCached); err != nil {
		t.Fatal(err)
	}
	if got := to.Counters()["cached->cached"]; got != 0 {
		t.Fatalf("no-op transition counted: %d", got)
	}
	if err := to.Promote(ctx, "task-44", TierPinned); err != nil {
		t.Fatal(err)
	}
	if err := to.Promote(ctx, "task-44", TierPinned); err != nil {
		t.Fatal(err)
	}
	c := to.Counters()
	if c["cached->pinned"] != 1 {
		t.Fatalf("counters: %v", c)
	}
}

func TestPromoteUnknownPage(t *testing.T) {
	to, _ := tierTestStore(t)
	ctx := context.Background()
	// Unknown key: SetPayload on a missing point is a Qdrant no-op; the
	// transition is recorded as new->cold path only if written — here we
	// expect no error and no crash.
	if err := to.Evict(ctx, "ghost"); err != nil {
		t.Fatalf("evict of unknown page must not error: %v", err)
	}
}

func TestEvictionCandidatesExcludePinned(t *testing.T) {
	to, _ := tierTestStore(t)
	ctx := context.Background()
	seedPages(t, to,
		page("task-44", TierPinned),
		page("task-45", TierCold),
		Page{Key: "tool-a1", TaskID: 46, SessionID: "ses_1", Tier: TierCached, Source: SourceTool},
	)
	got, err := to.EvictionCandidates(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("candidates: %d, want 2 (pinned excluded)", len(got))
	}
	for _, pg := range got {
		if pg.Tier == TierPinned {
			t.Fatalf("pinned page %s in candidates", pg.Key)
		}
	}
}

func TestTierOpsNotConfigured(t *testing.T) {
	to := NewTierOps(NewStore(Config{}))
	ctx := context.Background()
	if !errors.Is(to.Promote(ctx, "k", TierPinned), ErrNotConfigured) {
		t.Fatal("promote without URL must return ErrNotConfigured")
	}
	if !errors.Is(to.Evict(ctx, "k"), ErrNotConfigured) {
		t.Fatal("evict without URL must return ErrNotConfigured")
	}
	if _, err := to.EvictionCandidates(ctx, 0); !errors.Is(err, ErrNotConfigured) {
		t.Fatal("candidates without URL must return ErrNotConfigured")
	}
}

func TestSetPayloadMergesPayload(t *testing.T) {
	fs := newFakeStore()
	s := newStoreWith(Config{QdrantURL: "fake://qdrant", Instance: "it", Collection: "mmu_it", Dim: 8}, fs)
	ctx := context.Background()
	if err := s.UpsertPages(ctx, [][]float32{make([]float32, 8)}, page("task-44", TierCold)); err != nil {
		t.Fatal(err)
	}
	if err := fs.SetPayload(ctx, "mmu_it", map[string]any{"valid_until": "2026-01-01T00:00:00Z"}, []uint64{PageID("it", "task-44")}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetPages(ctx, Filter{Keys: []string{"task-44"}}, 0)
	if got[0].Tier != TierCold || got[0].ValidUntil != "2026-01-01T00:00:00Z" {
		t.Fatalf("set payload must merge, not replace: %+v", got[0])
	}
}
