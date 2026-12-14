package mmu

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"viktor/internal/history"
	"viktor/internal/memory"
)

// RRF constant (Cormack et al.): rank smoothing, 60 is the de-facto
// standard and matches the search_hybrid heritage.
const rrfK = 60

// HistorySearcher is the BM25 half (structural; *history.PG satisfies
// it). The string is the engine stamp ("bm25" / "ilike").
type HistorySearcher interface {
	Search(ctx context.Context, q history.Query) ([]history.Hit, string, error)
}

// SemanticSearcher is the vector half (structural; *memory.Searcher
// satisfies it).
type SemanticSearcher interface {
	Search(ctx context.Context, query string, opts memory.SearchOpts) ([]memory.Hit, error)
}

// Candidate is one RRF-merged task candidate before the exact stage.
type Candidate struct {
	TaskID  int64   `json:"task_id"`
	Score   float64 `json:"score"` // RRF score
	BM25RK  int     `json:"-"`     // rank in the BM25 list (0 = absent)
	SemRK   int     `json:"-"`     // rank in the semantic list (0 = absent)
	BM25Eng string  `json:"bm25_engine,omitempty"`
}

// TranslateResult is the two-stage outcome: RRF candidates plus the
// pages that actually exist in the mmu collection (the exact stage).
// Supported=false is the project degrade pattern: one half (or both)
// unavailable is a note, never an error.
type TranslateResult struct {
	Supported  bool        `json:"supported"`
	Query      string      `json:"query"`
	Candidates []Candidate `json:"candidates"`
	// BM25Engine is the history engine stamp ("bm25"/"ilike").
	BM25Engine string `json:"bm25_engine,omitempty"`
	// Pages are the mmu pages whose keys survived the exact stage,
	// in RRF order — the "semantic TLB" answer.
	Pages []Page   `json:"pages"`
	Notes []string `json:"notes,omitempty"`
	// Cached reports a TLB hit (translation served from cache).
	Cached bool `json:"cached"`
}

// TLBTTL is the translation cache's time-to-live; translations are
// stable for seconds, not minutes (the working set moves).
const TLBTTL = 30 * time.Second

// tlbCap bounds the cache; evictions are crude (oldest-expiry scan)
// because translations are cheap to recompute.
const tlbCap = 128

type tlbEntry struct {
	res *TranslateResult
	at  time.Time
}

// Translator is the hybrid TLB's address translator (card MMU-5.2):
// query + task state → RRF merge of history-BM25 and memory-semantic
// lists → candidate task ids → exact Qdrant fetch (must-filter by
// page key). Built on the existing search_hybrid halves, not a new
// subsystem; RRF runs in Go (the SQL variant is out of scope —
// ParadeDB has no vector column).
type Translator struct {
	history  HistorySearcher // nil = BM25 half off
	semantic SemanticSearcher
	store    *Store
	k        int // candidate pool per half
	ttl      time.Duration
	mu       sync.Mutex
	tlb      map[string]tlbEntry
}

// NewTranslator wires the halves; k ≤ 0 → 20 (the pool before the
// exact stage — larger than the final answer set).
func NewTranslator(h HistorySearcher, s SemanticSearcher, store *Store, k int) *Translator {
	if k <= 0 {
		k = 20
	}
	return &Translator{
		history: h, semantic: s, store: store,
		k: k, ttl: TLBTTL, tlb: map[string]tlbEntry{},
	}
}

// Translate runs the two-stage path. Degradation (AC): history or
// memory failing shrinks the candidate pool with a note; both failing
// or an unconfigured store answer Supported=false (the tool layer
// renders {supported:false}), the tracker path is never blocked.
func (t *Translator) Translate(ctx context.Context, query string, projectID int64) (*TranslateResult, error) {
	if t == nil || t.store == nil {
		return nil, fmt.Errorf("mmu: translator has no store")
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, fmt.Errorf("mmu: translate needs a query")
	}
	if res := t.cached(q, projectID); res != nil {
		return res, nil
	}

	res := &TranslateResult{Supported: true, Query: q}
	var lists [][]int64

	// Half 1: history BM25 over tool-call/task history.
	if t.history != nil {
		hits, engine, err := t.history.Search(ctx, history.Query{
			Text: q, ProjectID: projectID, Limit: t.k,
		})
		if err != nil {
			res.Notes = append(res.Notes, "history unavailable: "+err.Error())
		} else {
			ids := make([]int64, 0, len(hits))
			for _, h := range hits {
				if h.TaskID != 0 {
					ids = append(ids, h.TaskID)
				}
			}
			lists = append(lists, ids)
			res.BM25Engine = engine
		}
	} else {
		res.Notes = append(res.Notes, "history half off")
	}

	// Half 2: memory semantics.
	if t.semantic != nil {
		hits, err := t.semantic.Search(ctx, q, memory.SearchOpts{ProjectID: projectID, K: t.k})
		if err != nil {
			res.Notes = append(res.Notes, "memory unavailable: "+err.Error())
		} else {
			ids := make([]int64, 0, len(hits))
			for _, h := range hits {
				if h.TaskID != 0 {
					ids = append(ids, h.TaskID)
				}
			}
			lists = append(lists, ids)
		}
	} else {
		res.Notes = append(res.Notes, "semantic half off")
	}

	if len(lists) == 0 {
		res.Notes = append(res.Notes, "no retrieval half answered")
		res.Supported = false
		return res, nil
	}

	res.Candidates = rrfMerge(lists)

	// Stage 2: the exact fetch — candidate ids → page keys → one
	// must-filter query in Qdrant. Only pages actually resident in the
	// collection come back.
	keys := make([]string, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		keys = append(keys, fmt.Sprintf("task-%d", c.TaskID))
	}
	pages, err := t.store.GetPages(ctx, Filter{Keys: keys}, len(keys))
	if err != nil {
		if err == ErrNotConfigured {
			res.Notes = append(res.Notes, "mmu store not configured")
			res.Supported = false
			return res, nil
		}
		return nil, err
	}
	// The exact stage answers in RRF order regardless of the store's
	// internal point order.
	byKey := make(map[string]Page, len(pages))
	for _, p := range pages {
		byKey[p.Key] = p
	}
	ordered := make([]Page, 0, len(pages))
	for _, k := range keys {
		if p, ok := byKey[k]; ok {
			ordered = append(ordered, p)
		}
	}
	res.Pages = ordered
	t.put(q, projectID, res)
	return res, nil
}

// rrfMerge fuses ranked id-lists by reciprocal rank fusion. Output is
// deterministic: score desc, then id asc.
func rrfMerge(lists [][]int64) []Candidate {
	scores := map[int64]float64{}
	ranks := map[int64][2]int{}
	for li, list := range lists {
		for r, id := range list {
			if id == 0 {
				continue
			}
			scores[id] += 1.0 / float64(rrfK+r+1)
			var rk [2]int
			if prev, ok := ranks[id]; ok {
				rk = prev
			}
			if li == 0 {
				rk[0] = r + 1
			} else {
				rk[1] = r + 1
			}
			ranks[id] = rk
		}
	}
	out := make([]Candidate, 0, len(scores))
	for id, sc := range scores {
		rk := ranks[id]
		out = append(out, Candidate{TaskID: id, Score: sc, BM25RK: rk[0], SemRK: rk[1]})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].TaskID < out[j].TaskID
	})
	return out
}

// cached answers from the TLB when a fresh entry exists.
func (t *Translator) cached(q string, projectID int64) *TranslateResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.tlb[tlbKey(q, projectID)]
	if !ok || time.Since(e.at) > t.ttl {
		return nil
	}
	cp := *e.res
	cp.Cached = true
	return &cp
}

func (t *Translator) put(q string, projectID int64, res *TranslateResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.tlb) >= tlbCap {
		// Drop expired first; if nothing expired, drop one arbitrary
		// (map order) entry — retranslation is cheap.
		dropped := false
		now := time.Now()
		for k, e := range t.tlb {
			if now.Sub(e.at) > t.ttl {
				delete(t.tlb, k)
				dropped = true
			}
		}
		if !dropped {
			for k := range t.tlb {
				delete(t.tlb, k)
				break
			}
		}
	}
	cp := *res
	cp.Cached = false
	t.tlb[tlbKey(q, projectID)] = tlbEntry{res: &cp, at: time.Now()}
}

func tlbKey(q string, projectID int64) string {
	return fmt.Sprintf("%d|%s", projectID, q)
}
