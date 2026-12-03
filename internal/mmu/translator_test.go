package mmu

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"viktor/internal/history"
	"viktor/internal/memory"
)

type fakeHistory struct {
	hits  []history.Hit
	eng   string
	err   error
	calls int
}

func (f *fakeHistory) Search(_ context.Context, _ history.Query) ([]history.Hit, string, error) {
	f.calls++
	if f.err != nil {
		return nil, "", f.err
	}
	return f.hits, f.eng, nil
}

type fakeSemantic struct {
	hits []memory.Hit
	err  error
}

func (f *fakeSemantic) Search(_ context.Context, _ string, _ memory.SearchOpts) ([]memory.Hit, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.hits, nil
}

func histHits(ids ...int64) []history.Hit {
	out := make([]history.Hit, len(ids))
	for i, id := range ids {
		out[i] = history.Hit{TaskID: id, Kind: "task"}
	}
	return out
}

func semHits(ids ...int64) []memory.Hit {
	out := make([]memory.Hit, len(ids))
	for i, id := range ids {
		out[i] = memory.Hit{TaskID: id, ChunkType: "task"}
	}
	return out
}

func TestRRFMergeDeterministicAndFused(t *testing.T) {
	// id 7: 1st in both lists → top; id 5: 2nd+3rd; id 9: 3rd only.
	got := rrfMerge([][]int64{
		{7, 5, 9},
		{7, 3, 5},
	})
	if len(got) != 4 {
		t.Fatalf("merge: %+v", got)
	}
	if got[0].TaskID != 7 || got[0].BM25RK != 1 || got[0].SemRK != 1 {
		t.Fatalf("top: %+v", got[0])
	}
	// id 5 (ranks 2 and 3) beats id 3 (rank 2 once) and 9 (rank 3).
	if got[1].TaskID != 5 {
		t.Fatalf("second: %+v", got[1])
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Score < got[i].Score {
			t.Fatalf("score order: %+v", got)
		}
	}
	// Determinism: same input, same output.
	again := rrfMerge([][]int64{{7, 5, 9}, {7, 3, 5}})
	for i := range got {
		if got[i].TaskID != again[i].TaskID || got[i].Score != again[i].Score {
			t.Fatal("two merges diverged")
		}
	}
}

func translatorSetup(t *testing.T, h HistorySearcher, s SemanticSearcher) (*Translator, *Store, *fakeStore) {
	t.Helper()
	store, fs := newTestStore(t)
	return NewTranslator(h, s, store, 0), store, fs
}

func TestTranslateTwoStagePath(t *testing.T) {
	fh := &fakeHistory{hits: histHits(44, 45), eng: "bm25"}
	fs2 := &fakeSemantic{hits: semHits(44, 77)}
	tr, store, _ := translatorSetup(t, fh, fs2)
	ctx := context.Background()
	// Only 44 and 45 exist in the mmu collection; 77 and others absent.
	seedPagesByKeys(t, store, "task-44", "task-45")

	res, err := tr.Translate(ctx, "broken pipeline", 8)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Supported || res.BM25Engine != "bm25" {
		t.Fatalf("result: %+v", res)
	}
	// Candidates are the RRF merge of both halves.
	if len(res.Candidates) != 3 || res.Candidates[0].TaskID != 44 {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
	// Exact stage: only resident pages survive, in RRF order.
	if len(res.Pages) != 2 || res.Pages[0].Key != "task-44" || res.Pages[1].Key != "task-45" {
		t.Fatalf("pages: %+v", res.Pages)
	}
	// TLB: second identical call is cached, halves untouched.
	before := fh.calls
	res2, err := tr.Translate(ctx, "broken pipeline", 8)
	if err != nil || !res2.Cached || fh.calls != before {
		t.Fatalf("tlb: %+v calls=%d", res2, fh.calls)
	}
	// Different project = different cache key → real call.
	if _, err := tr.Translate(ctx, "broken pipeline", 9); err != nil || res2.Cached && fh.calls == before {
		t.Fatalf("project key: calls=%d", fh.calls)
	}
}

func TestTranslateDegradesHalfByHalf(t *testing.T) {
	ctx := context.Background()
	// History down, semantic up → still supported, note present.
	tr, store, _ := translatorSetup(t,
		&fakeHistory{err: errors.New("pg is down")},
		&fakeSemantic{hits: semHits(44)})
	seedPagesByKeys(t, store, "task-44")
	res, err := tr.Translate(ctx, "q", 8)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Supported || len(res.Pages) != 1 || len(res.Notes) != 1 ||
		!strings.Contains(res.Notes[0], "history unavailable") {
		t.Fatalf("history-down degrade: %+v", res)
	}

	// Semantic down, history up → the mirror case.
	tr2, store2, _ := translatorSetup(t,
		&fakeHistory{hits: histHits(44), eng: "ilike"},
		&fakeSemantic{err: errors.New("ollama is down")})
	seedPagesByKeys(t, store2, "task-44")
	res, err = tr2.Translate(ctx, "q", 8)
	if err != nil || !res.Supported || len(res.Pages) != 1 ||
		!strings.Contains(res.Notes[0], "memory unavailable") {
		t.Fatalf("memory-down degrade: %+v (%v)", res, err)
	}

	// Both down → supported:false (the tool layer renders the note),
	// never an error — the exact path stays untouched.
	tr3, _, _ := translatorSetup(t,
		&fakeHistory{err: errors.New("pg is down")},
		&fakeSemantic{err: errors.New("qdrant is down")})
	res, err = tr3.Translate(ctx, "q", 8)
	if err != nil || res.Supported || len(res.Candidates) != 0 {
		t.Fatalf("both-down degrade: %+v (%v)", res, err)
	}
}

func TestTranslateStoreNotConfigured(t *testing.T) {
	tr, store, _ := translatorSetup(t,
		&fakeHistory{hits: histHits(44), eng: "bm25"},
		&fakeSemantic{hits: semHits(44)})
	store.cfg.QdrantURL = ""
	res, err := tr.Translate(context.Background(), "q", 8)
	if err != nil || res.Supported || len(res.Candidates) == 0 {
		t.Fatalf("store degrade: %+v (%v)", res, err)
	}
	var nilT *Translator
	if _, err := nilT.Translate(context.Background(), "q", 8); err == nil {
		t.Fatal("nil translator must fail")
	}
	if _, err := tr.Translate(context.Background(), "  ", 8); err == nil {
		t.Fatal("empty query must fail")
	}
}

func TestTLBCacheExpiryAndCap(t *testing.T) {
	tr, _, _ := translatorSetup(t,
		&fakeHistory{hits: histHits(44), eng: "bm25"},
		&fakeSemantic{})
	tr.ttl = 500 * time.Millisecond
	ctx := context.Background()
	if _, err := tr.Translate(ctx, "q", 8); err != nil {
		t.Fatal(err)
	}
	if res := tr.cached("q", 8); res == nil {
		t.Fatal("fresh entry must exist")
	}
	time.Sleep(600 * time.Millisecond)
	if res := tr.cached("q", 8); res != nil {
		t.Fatal("expired entry must not serve")
	}
	// Cap: overfilling evicts instead of growing unboundedly.
	for i := 0; i < tlbCap+10; i++ {
		tr.put(strings.Repeat("q", i+1), 0, &TranslateResult{})
	}
	tr.mu.Lock()
	n := len(tr.tlb)
	tr.mu.Unlock()
	if n > tlbCap {
		t.Fatalf("cache size %d exceeds cap %d", n, tlbCap)
	}
}
