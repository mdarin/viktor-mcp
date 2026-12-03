package mmu

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"viktor/internal/memory"
)

// mmuIntegrationURL gates the live-Qdrant suite on the same env var as
// the memory integration tests (card #844): without it the tests SKIP.
//
//	VIKTOR_QDRANT_TEST_URL=http://localhost:16333 go test ./internal/mmu -run TestMMUIntegration -v
func mmuIntegrationURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("VIKTOR_QDRANT_TEST_URL")
	if url == "" {
		t.Skip("integration test: set VIKTOR_QDRANT_TEST_URL to a real Qdrant (make test-integration)")
	}
	return url
}

// integEmbedder is a deterministic embedder (FNV-seeded vector, memory
// card #844 pattern): same text → same vector, different texts differ.
type integEmbedder struct{ dim int }

func (e *integEmbedder) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec := make([]float32, e.dim)
		h := memory.FNV64a(text)
		for j := range vec {
			h = h*1099511628211 + uint64(j)
			vec[j] = float32(h%1000) / 1000.0
		}
		out[i] = vec
	}
	return out, nil
}

func newIntegStore(t *testing.T, url string) *Store {
	t.Helper()
	coll := fmt.Sprintf("viktor_mmu_it_%d", time.Now().UnixNano())
	cfg := Config{QdrantURL: url, APIKey: os.Getenv("VIKTOR_QDRANT_TEST_API_KEY"), Instance: "it", Collection: coll, Dim: 8}
	s := NewStore(cfg)
	t.Cleanup(func() { _ = memory.NewQdrant(url, cfg.APIKey).DeleteCollection(context.Background(), coll) })
	return s
}

func TestMMUIntegrationEnsureIdempotent(t *testing.T) {
	url := mmuIntegrationURL(t)
	s := newIntegStore(t, url)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := s.EnsureCollection(ctx); err != nil {
			t.Skipf("qdrant unreachable: %v", err)
		}
	}
	n, err := s.Count(ctx)
	if err != nil || n != 0 {
		t.Fatalf("fresh collection must be empty, got %d (%v)", n, err)
	}
}

func TestMMUIntegrationUpsertGetDelete(t *testing.T) {
	url := mmuIntegrationURL(t)
	s := newIntegStore(t, url)
	ctx := context.Background()
	vec := make([]float32, 8)
	err := s.UpsertPages(ctx, [][]float32{vec}, page("task-44", TierPinned))
	if err != nil {
		t.Skipf("qdrant unreachable: %v", err)
	}
	// task_id filter (payload index path).
	got, err := s.GetPages(ctx, Filter{TaskID: 44}, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("by task_id: %d pages (%v)", len(got), err)
	}
	if got[0].Tier != TierPinned || got[0].SessionID != "ses_1" {
		t.Fatalf("payload round-trip: %+v", got[0])
	}
	// session_id filter.
	got, err = s.GetPages(ctx, Filter{SessionID: "ses_1"}, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("by session_id: %d pages (%v)", len(got), err)
	}
	// keys filter.
	got, err = s.GetPages(ctx, Filter{Keys: []string{"task-44"}}, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("by keys: %d pages (%v)", len(got), err)
	}
	// tier filter: cold excludes the pinned page.
	got, _ = s.GetPages(ctx, Filter{Tier: TierCold}, 0)
	if len(got) != 0 {
		t.Fatalf("tier filter leaked: %d pages", len(got))
	}
	// re-upsert is an update, not a duplicate.
	if err := s.UpsertPages(ctx, [][]float32{vec}, page("task-44", TierCold)); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetPages(ctx, Filter{TaskID: 44, Tier: TierCold}, 0)
	if len(got) != 1 || got[0].Tier != TierCold {
		t.Fatalf("re-upsert must overwrite: %+v", got)
	}
	if n, _ := s.Count(ctx); n != 1 {
		t.Fatalf("count after re-upsert: %d, want 1", n)
	}
	// delete.
	if err := s.DeletePages(ctx, "task-44"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Count(ctx); n != 0 {
		t.Fatalf("count after delete: %d, want 0", n)
	}
}

func TestMMUIntegrationTierTransitions(t *testing.T) {
	url := mmuIntegrationURL(t)
	s := newIntegStore(t, url)
	ctx := context.Background()
	vec := make([]float32, 8)
	if err := s.UpsertPages(ctx, [][]float32{vec}, page("task-44", TierCold)); err != nil {
		t.Skipf("qdrant unreachable: %v", err)
	}
	to := NewTierOps(s)
	if err := to.Promote(ctx, "task-44", TierPinned); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPages(ctx, Filter{Tier: TierPinned}, 0)
	if err != nil || len(got) != 1 || got[0].Key != "task-44" {
		t.Fatalf("promoted page not found by tier filter: %d (%v)", len(got), err)
	}
	if err := to.Evict(ctx, "task-44"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetPages(ctx, Filter{Tier: TierPinned}, 0)
	if len(got) != 0 {
		t.Fatalf("evicted page still pinned: %d", len(got))
	}
	cands, err := to.EvictionCandidates(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].Key != "task-44" {
		t.Fatalf("eviction candidates after evict: %+v", cands)
	}
	if c := to.Counters()["pinned->cold"]; c != 1 {
		t.Fatalf("counters: %v", to.Counters())
	}
}

func TestMMUIntegrationE2ETaskToPage(t *testing.T) {
	url := mmuIntegrationURL(t)
	s := newIntegStore(t, url)
	ctx := context.Background()
	// Deterministic embedder (memory card #844 pattern): the e2e proves
	// task → page → task_id retrieval through a real Qdrant without
	// requiring Ollama; the Ollama path is covered by memory's suite.
	p := NewPipeline(s, &integEmbedder{dim: 8}, "bge-m3")
	tasks := []memory.Task{
		{ID: 1663, ProjectID: 8, Title: "mmu: task-to-page pipeline", Description: "create page from task, find it by task_id"},
		{ID: 1664, ProjectID: 8, Title: "mmu: fault handler", Description: "intercept tool calls in registry"},
	}
	if err := p.UpsertTaskPages(ctx, "ses_e2e", tasks...); err != nil {
		t.Skipf("qdrant unreachable: %v", err)
	}
	got, err := p.GetTaskPages(ctx, 1663, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("e2e retrieval by task_id: %d pages (%v)", len(got), err)
	}
	if got[0].Key != "task-1663" || got[0].Tier != TierCold || got[0].Source != SourceTask {
		t.Fatalf("e2e page shape: %+v", got[0])
	}
	// The other task is not leaked by the filter.
	if got, _ := p.GetTaskPages(ctx, 9999, 0); len(got) != 0 {
		t.Fatalf("foreign task_id leaked: %d", len(got))
	}
	// Tier transition on top of the pipeline page (phase 1 composition).
	to := NewTierOps(s)
	if err := to.Promote(ctx, "task-1663", TierPinned); err != nil {
		t.Fatal(err)
	}
	got, _ = p.GetTaskPages(ctx, 1663, 0)
	if got[0].Tier != TierPinned {
		t.Fatalf("promote after pipeline upsert: %+v", got[0])
	}
}

func TestMMUIntegrationDimMismatchFailFast(t *testing.T) {
	url := mmuIntegrationURL(t)
	coll := fmt.Sprintf("viktor_mmu_it_dim_%d", time.Now().UnixNano())
	client := memory.NewQdrant(url, os.Getenv("VIKTOR_QDRANT_TEST_API_KEY"))
	t.Cleanup(func() { _ = client.DeleteCollection(context.Background(), coll) })
	if err := client.CreateCollection(context.Background(), coll, 4); err != nil {
		t.Skipf("qdrant unreachable: %v", err)
	}
	s := newStoreWith(Config{QdrantURL: url, APIKey: os.Getenv("VIKTOR_QDRANT_TEST_API_KEY"), Instance: "it", Collection: coll, Dim: 8}, client)
	err := s.EnsureCollection(context.Background())
	if err == nil {
		t.Fatal("dim mismatch must fail fast")
	}
	if want := "has dim 4"; !strings.Contains(err.Error(), want) {
		t.Fatalf("error must mention dimension, got: %v", err)
	}
}
