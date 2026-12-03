package mmu

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"viktor/internal/memory"
)

// fakeStore records calls and keeps points in memory; enough to unit
// test the mmu layer without a live Qdrant.
type fakeStore struct {
	mu        sync.Mutex
	exists    bool
	dim       int
	points    map[uint64]memory.Point
	indexes   []string
	calls     []string
	failOn    string // call name suffix that must fail
}

func newFakeStore() *fakeStore {
	return &fakeStore{points: map[uint64]memory.Point{}}
}

func (f *fakeStore) record(op string) error {
	f.calls = append(f.calls, op)
	if f.failOn != "" && strings.HasSuffix(op, f.failOn) {
		return fmt.Errorf("fake failure on %s", op)
	}
	return nil
}

func (f *fakeStore) CollectionExists(_ context.Context, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exists, f.record("CollectionExists")
}

func (f *fakeStore) CreateCollection(_ context.Context, _ string, dim int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exists, f.dim = true, dim
	return f.record("CreateCollection")
}

func (f *fakeStore) CreatePayloadIndex(_ context.Context, _, field, schema string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.indexes = append(f.indexes, field+":"+schema)
	return f.record("CreatePayloadIndex:"+field)
}

func (f *fakeStore) Upsert(_ context.Context, _ string, points []memory.Point) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range points {
		f.points[p.ID] = p
	}
	return f.record("Upsert")
}

func (f *fakeStore) DeletePoints(_ context.Context, _ string, ids []uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		delete(f.points, id)
	}
	return f.record("DeletePoints")
}

func (f *fakeStore) SetPayload(_ context.Context, _ string, payload map[string]any, ids []uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		p, ok := f.points[id]
		if !ok {
			continue
		}
		for k, v := range payload {
			p.Payload[k] = v
		}
		f.points[id] = p
	}
	return f.record("SetPayload")
}

func (f *fakeStore) ScrollByFilter(_ context.Context, _ string, filter *memory.SearchFilter, limit int) ([]memory.Point, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.record("ScrollByFilter"); err != nil {
		return nil, err
	}
	var out []memory.Point
	for _, p := range f.points {
		if matchMust(filter, p.Payload) {
			out = append(out, p)
			if len(out) >= limit {
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeStore) Count(_ context.Context, _ string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.points)), f.record("Count")
}

// matchMust is a minimal matcher for the filter shape mmu builds.
func matchMust(f *memory.SearchFilter, payload map[string]any) bool {
	if f == nil {
		return true
	}
	for _, cond := range f.MustNot {
		key, _ := cond["key"].(string)
		m, _ := cond["match"].(map[string]any)
		val, ok := m["value"]
		if !ok {
			continue
		}
		if got, inPayload := payload[key]; inPayload {
			if s, isStr := got.(string); isStr && s == val.(string) {
				return false // excluded by must_not
			}
			if g, isF := got.(float64); isF {
				switch want := val.(type) {
				case float64:
					if g == want {
						return false
					}
				case int64:
					if g == float64(want) {
						return false
					}
				}
			}
		}
	}
	for _, cond := range f.Must {
		key, _ := cond["key"].(string)
		m, _ := cond["match"].(map[string]any)
		val, hasValue := m["value"]
		anyVals, hasAny := m["any"].([]string)
		if !hasValue && !hasAny {
			continue
		}
		got, inPayload := payload[key]
		if !inPayload {
			return false
		}
		if hasAny {
			s, ok := got.(string)
			if !ok || !containsStr(anyVals, s) {
				return false
			}
			continue
		}
		switch want := val.(type) {
		case string:
			if s, ok := got.(string); !ok || s != want {
				return false
			}
		case int64, float64:
			var f, w float64
			switch n := got.(type) {
			case float64:
				f = n
			case int64:
				f = float64(n)
			default:
				return false
			}
			switch n := val.(type) {
			case float64:
				w = n
			case int64:
				w = float64(n)
			default:
				return false
			}
			if f != w {
				return false
			}
		case []string:
			s, ok := got.(string)
			if !ok || !containsStr(want, s) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func newTestStore(t *testing.T) (*Store, *fakeStore) {
	t.Helper()
	fs := newFakeStore()
	// QdrantURL is set so ErrNotConfigured guards (TestDegrade*) don't
	// trip in normal unit tests; the fake store never dials it.
	return newStoreWith(Config{QdrantURL: "fake://qdrant", Instance: "it", Collection: "mmu_it", Dim: 8}, fs), fs
}

func page(key string, tier Tier) Page {
	return Page{
		Key:       key,
		Text:      "body of " + key,
		TaskID:    44,
		SessionID: "ses_1",
		Tier:      tier,
		Source:    SourceTask,
	}
}

func TestEnsureCollectionIdempotent(t *testing.T) {
	s, fs := newTestStore(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := s.EnsureCollection(ctx); err != nil {
			t.Fatal(err)
		}
	}
	creates := 0
	for _, c := range fs.calls {
		if c == "CreateCollection" {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("CreateCollection called %d times, want 1 (idempotent)", creates)
	}
	if len(fs.indexes) != len(payloadIndexes)*2 {
		t.Fatalf("payload indexes: %v", fs.indexes)
	}
	if fs.dim != 8 {
		t.Fatalf("dim %d, want 8", fs.dim)
	}
}

func TestUpsertGetDeleteRoundTrip(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	vec := make([]float32, 8)
	if err := s.UpsertPages(ctx, [][]float32{vec}, page("task-44", TierCached)); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPages(ctx, Filter{TaskID: 44}, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("by task_id: %d pages (%v)", len(got), err)
	}
	if got[0].Key != "task-44" || got[0].Tier != TierCached {
		t.Fatalf("page round-trip: %+v", got[0])
	}
	if got[0].CreatedAt == "" {
		t.Fatal("created_at must be filled on first upsert")
	}
	if got[0].Expired(time.Now()) {
		t.Fatal("page without valid_until must not expire")
	}

	// Tier filter excludes other tiers.
	if err := s.UpsertPages(ctx, [][]float32{vec}, Page{Key: "task-45", TaskID: 45, SessionID: "ses_1", Tier: TierCold, Source: SourceTask}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetPages(ctx, Filter{Tier: TierPinned}, 0); len(got) != 0 {
		t.Fatalf("tier filter: expected no pinned pages, got %d", len(got))
	}

	// Delete by key removes exactly the page.
	if err := s.DeletePages(ctx, "task-44"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetPages(ctx, Filter{TaskID: 44}, 0); len(got) != 0 {
		t.Fatalf("after delete: %d pages", len(got))
	}
}

func TestGetPagesBySessionAndKeys(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	vec := make([]float32, 8)
	pages := []Page{
		page("task-44", TierPinned),
		{Key: "tool-a1", TaskID: 44, SessionID: "ses_2", Tier: TierCached, Source: SourceTool},
	}
	if err := s.UpsertPages(ctx, [][]float32{vec, vec}, pages...); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPages(ctx, Filter{SessionID: "ses_2"}, 0)
	if err != nil || len(got) != 1 || got[0].Key != "tool-a1" {
		t.Fatalf("by session: %d pages (%v)", len(got), err)
	}
	got, err = s.GetPages(ctx, Filter{Keys: []string{"task-44", "tool-a1"}}, 0)
	if err != nil || len(got) != 2 {
		t.Fatalf("by keys: %d pages (%v)", len(got), err)
	}
	got, _ = s.GetPages(ctx, Filter{}, 1)
	if len(got) != 1 {
		t.Fatalf("limit must cap results, got %d", len(got))
	}
}

func TestValidatePage(t *testing.T) {
	cases := []struct {
		name string
		page Page
		want string
	}{
		{"empty key", Page{Tier: TierCold}, "key is empty"},
		{"bad key chars", Page{Key: "a b", Tier: TierCold}, "must not contain"},
		{"empty tier", Page{Key: "k"}, "tier is empty"},
		{"unknown tier", Page{Key: "k", Tier: "hot"}, "unknown tier"},
		{"negative task", Page{Key: "k", Tier: TierCold, TaskID: -1}, "negative task_id"},
		{"bad valid_until", Page{Key: "k", Tier: TierCold, ValidUntil: "yesterday"}, "not RFC3339"},
	}
	for _, tc := range cases {
		err := validatePage(tc.page)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}
	if err := validatePage(page("task-44", TierPinned)); err != nil {
		t.Fatalf("valid page rejected: %v", err)
	}
}

func TestUpsertValidation(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	vec := make([]float32, 8)
	// Unknown tier must be rejected at the boundary.
	if err := s.UpsertPages(ctx, [][]float32{vec}, Page{Key: "k", Tier: "hot"}); err == nil {
		t.Fatal("unknown tier must fail")
	}
	// Vector/page count mismatch must fail.
	if err := s.UpsertPages(ctx, [][]float32{}, page("task-44", TierCold)); err == nil {
		t.Fatal("vector/page count mismatch must fail")
	}
	// A minimal page with an explicit tier is valid (session_id is optional).
	if err := s.UpsertPages(ctx, [][]float32{vec}, Page{Key: "tool-b1", Tier: TierCold, Source: SourceTool}); err != nil {
		t.Fatalf("minimal page rejected: %v", err)
	}
}

func TestPageIDStableAndNamespaced(t *testing.T) {
	id1, id2 := PageID("inst", "task-44"), PageID("inst", "task-44")
	if id1 != id2 {
		t.Fatal("page id must be deterministic")
	}
	if PageID("a", "task-44") == PageID("b", "task-44") {
		t.Fatal("different instances must not collide")
	}
	if PageID("inst", "task-44") == memory.FNV64a("inst/task-44") {
		t.Fatal("mmu ids must be namespaced away from memory point ids")
	}
}

func TestExpired(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour).UTC().Format(time.RFC3339)
	future := now.Add(time.Hour).UTC().Format(time.RFC3339)
	if !(Page{ValidUntil: past}).Expired(now) {
		t.Fatal("past deadline must expire")
	}
	if (Page{ValidUntil: future}).Expired(now) {
		t.Fatal("future deadline must not expire")
	}
	if (Page{ValidUntil: "not-a-date"}).Expired(now) {
		t.Fatal("malformed deadline must not expire (caller decides)")
	}
}

func TestDegradeNotConfigured(t *testing.T) {
	s := NewStore(Config{})
	ctx := context.Background()
	if !errors.Is(s.UpsertPages(ctx, [][]float32{{1}}, page("k", TierCold)), ErrNotConfigured) {
		t.Fatal("upsert without URL must return ErrNotConfigured")
	}
	if _, err := s.GetPages(ctx, Filter{}, 0); !errors.Is(err, ErrNotConfigured) {
		t.Fatal("get without URL must return ErrNotConfigured")
	}
	if err := s.DeletePages(ctx, "k"); !errors.Is(err, ErrNotConfigured) {
		t.Fatal("delete without URL must return ErrNotConfigured")
	}
	if _, err := s.Count(ctx); !errors.Is(err, ErrNotConfigured) {
		t.Fatal("count without URL must return ErrNotConfigured")
	}
}

func TestFormatCost(t *testing.T) {
	if formatCost(1e6) != "1000000" {
		t.Fatalf("formatCost(1e6) = %s", formatCost(1e6))
	}
}
