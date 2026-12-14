package mmu

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"
	"unicode"
)

// Card MMU-5.3: does the two-stage (RRF of lexical + vector halves)
// address translation hit the right page more often than the pure
// vector channel? The experiment runs on a deterministic corpus with
// a hash bag-of-words embedder (the vector half) and an idf-weighted
// term-overlap matcher (the lexical half standing in for BM25 — same
// rank fusion, no ParadeDB needed). Everything is deterministic, so
// the numbers in docs/MMU-ACCURACY.md are reproducible by rerunning
// this test.

const accDim = 64

// accEmbed is the vector half: deterministic bag-of-words hashing.
func accEmbed(text string) []float32 {
	v := make([]float32, accDim)
	for _, term := range accTerms(text) {
		h := fnv32(term) % accDim
		v[h]++
	}
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	norm = math.Sqrt(norm)
	if norm == 0 {
		return v
	}
	for i := range v {
		v[i] /= float32(norm)
	}
	return v
}

func accTerms(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func fnv32(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

func cosine(a, b []float32) float64 {
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot
}

// accCorpus is the golden corpus: 24 pages ("tasks"), each a title +
// body; queries below name their single right page.
var accCorpus = []struct{ key, text string }{
	{"task-1", "payment pipeline retries: the checkout payment pipeline retries failed charges three times with exponential backoff"},
	{"task-2", "kanban board setup: kanban_setup creates todo in-progress done buckets and moves cards by name"},
	{"task-3", "session restore replays the working set: after a process restart the restore brings pinned and cached pages back"},
	{"task-4", "fault detector: when a tool asks for an evicted page the detector journals a fault event and auto-pins"},
	{"task-5", "prefetch policy: if the active task blocks another task the blocked task's pages are promoted to cached"},
	{"task-6", "rrf translator merges bm25 and semantic rankings with reciprocal rank fusion into one candidate set"},
	{"task-7", "write path ingests tool results as pages asynchronously through a bounded queue with drop counters"},
	{"task-8", "tier operations promote and evict pages between pinned cached and cold tiers in the vector store"},
	{"task-9", "working set view mirrors the session working set into a vikunja task description block, merge-synced"},
	{"task-10", "page registry sqlite ledger tracks page access faults and the working set journal for every session"},
	{"task-11", "eviction candidates: coldest lowest-recovery-cost pages leave first when the working set exceeds budget"},
	{"task-12", "task dependency graph walks subtask blocking and blocked relations two levels deep, cycle-proof"},
	{"task-13", "embedding model bge-m3 serves both the memory index and the mmu page store for comparable vectors"},
	{"task-14", "qdrant collection per instance: payload indexes on tier session and source drive filtered scans"},
	{"task-15", " Vikunja api client retries idempotent gets and surfaces http errors with task context"},
	{"task-16", "today actions score open tasks by due date priority and stale reclaim weights for the daily board"},
	{"task-17", "commit flow: a card closes only after its commit lands, the evidence comment references the sha"},
	{"task-18", "reflection journal stores instance-scoped notes; the store cache keeps one store per instance"},
	{"task-19", "hybrid search merges exact tracker filtering with semantic memory hits, memory-first slot reservation"},
	{"task-20", "shadow store mirrors task rows for the semantic memory indexer; ghost sweep flags orphans"},
	{"task-21", "batch operations create update and move many tasks in one call with per-item results"},
	{"task-22", "label management: machine labels fault and working_set are excluded from today's open-task lists"},
	{"task-23", "history bm25 index over task documents lives in postgres with paradedb match and an ilike fallback"},
	{"task-24", "restore skips stale pages missing from the index, journals them and keeps the vitrine intent"},
}

// accGolden is the golden query set: each query names its right page.
// Three query kinds: exact-lexical, paraphrase, and ambiguous.
var accGolden = []struct{ query, want string }{
	{"payment retries with exponential backoff", "task-1"},
	{"how does kanban setup arrange buckets", "task-2"},
	{"restore session working set after restart", "task-3"},
	{"page fault detected for evicted page", "task-4"},
	{"prefetch pages of a blocked task", "task-5"},
	{"reciprocal rank fusion candidate set", "task-6"},
	{"async ingestion of tool results", "task-7"},
	{"evict the coldest page first", "task-11"},
	{"mirror working set into a task description", "task-9"},
	{"bm25 index over task documents", "task-23"},
	{"stale pages missing from the index", "task-24"},
	{"walk subtask and blocking relations", "task-12"},
}

// accRanked renders one channel's ranking of the corpus for a query.
func accRanked(query string, score func(q, doc string) float64) []string {
	type row struct {
		key string
		s   float64
	}
	rows := make([]row, 0, len(accCorpus))
	for _, c := range accCorpus {
		rows = append(rows, row{c.key, score(query, c.text)})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].s != rows[j].s {
			return rows[i].s > rows[j].s
		}
		return rows[i].key < rows[j].key
	})
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.key
	}
	return out
}

// vectorChannel: the pure vector baseline — cosine over hash embeddings.
func vectorChannel(query string) []string {
	return accRanked(query, func(q, doc string) float64 {
		return cosine(accEmbed(q), accEmbed(doc))
	})
}

// lexicalChannel: the BM25 stand-in — idf-weighted term overlap.
func lexicalChannel(query string) []string {
	idf := map[string]float64{}
	for _, c := range accCorpus {
		seen := map[string]bool{}
		for _, term := range accTerms(c.text) {
			if !seen[term] {
				idf[term] += 1
				seen[term] = true
			}
		}
	}
	for t, df := range idf {
		idf[t] = math.Log(float64(len(accCorpus)+1) / (df + 0.5))
	}
	return accRanked(query, func(q, doc string) float64 {
		docTerms := map[string]bool{}
		for _, term := range accTerms(doc) {
			docTerms[term] = true
		}
		var s float64
		for _, term := range accTerms(q) {
			if docTerms[term] {
				s += idf[term]
			}
		}
		return s
	})
}

// twoStageChannel: RRF(lexical, vector) — the translator's stage 1.
func twoStageChannel(query string) []string {
	merged := rrfMerge([][]int64{
		idsOf(lexicalChannel(query)),
		idsOf(vectorChannel(query)),
	})
	out := make([]string, len(merged))
	for i, c := range merged {
		out[i] = fmt.Sprintf("task-%d", c.TaskID)
	}
	return out
}

func idsOf(keys []string) []int64 {
	out := make([]int64, len(keys))
	for i, k := range keys {
		var id int64
		fmt.Sscanf(k, "task-%d", &id)
		out[i] = id
	}
	return out
}

// rankAt returns the 1-based rank of want in the ranking.
func rankAt(ranking []string, want string) int {
	for i, k := range ranking {
		if k == want {
			return i + 1
		}
	}
	return len(ranking) + 1
}

// TestTwoStageAccuracyBenchmark is the MMU-5.3 experiment: hit@1,
// hit@3 and MRR for the pure vector channel vs the two-stage RRF
// channel over the golden set. The report with the numbers lives in
// docs/MMU-ACCURACY.md and in the card.
func TestTwoStageAccuracyBenchmark(t *testing.T) {
	type scores struct {
		name   string
		h1, h3 float64
		mrr    float64
	}
	run := func(name string, ch func(string) []string) scores {
		s := scores{name: name}
		for _, g := range accGolden {
			r := rankAt(ch(g.query), g.want)
			if r == 1 {
				s.h1++
			}
			if r <= 3 {
				s.h3++
			}
			s.mrr += 1.0 / float64(r)
		}
		n := float64(len(accGolden))
		s.h1, s.h3, s.mrr = s.h1/n, s.h3/n, s.mrr/n
		return s
	}
	vec := run("pure vector", vectorChannel)
	lex := run("pure lexical (bm25 stand-in)", lexicalChannel)
	two := run("two-stage rrf", twoStageChannel)

	t.Logf("golden set: %d queries, corpus: %d pages, dim=%d", len(accGolden), len(accCorpus), accDim)
	for _, s := range []scores{vec, lex, two} {
		t.Logf("%-28s hit@1=%.2f hit@3=%.2f mrr=%.3f", s.name, s.h1, s.h3, s.mrr)
	}

	// The AC is the comparative report; the harness additionally pins
	// the hypothesis: two-stage must not be worse than the pure vector
	// channel on any of the three metrics (an honest regression would
	// fail here and go to the card as a valid experiment outcome).
	if two.h1 < vec.h1 || two.h3 < vec.h3 || two.mrr < vec.mrr {
		t.Fatalf("two-stage regressed vs vector: hit@1 %.2f<%.2f hit@3 %.2f<%.2f mrr %.3f<%.3f",
			two.h1, vec.h1, two.h3, vec.h3, two.mrr, vec.mrr)
	}
}
