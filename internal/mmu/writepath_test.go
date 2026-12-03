package mmu

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fakeEmbedder (pipeline_test.go) records texts; reuse here.

func writePathSetup(t *testing.T, depth int, policy WritePolicy) (*WritePath, *fakeEmbedder) {
	t.Helper()
	s, _ := newTestStore(t)
	emb := &fakeEmbedder{}
	w := NewWritePath(s, emb, "", depth, policy)
	w.Start()
	t.Cleanup(w.Stop)
	return w, emb
}

func toolPage(key, tool, text string) Page {
	return Page{
		Key: key, Text: text, Tool: tool,
		Source: SourceTool, SessionID: "ses_1", Tier: TierCached,
	}
}

func TestWritePathPolicyAdmission(t *testing.T) {
	p := DefaultWritePolicy()
	// Long enough, not denied → admitted, unchanged.
	if txt, ok := p.Admit("task_get", strings.Repeat("x", 120)); !ok || txt == "" {
		t.Fatalf("admit: %q %v", txt, ok)
	}
	// Too short → noise.
	if _, ok := p.Admit("task_get", "ok"); ok {
		t.Fatal("tiny result must be rejected")
	}
	// Denied tool.
	if _, ok := p.Admit("mmu_status", strings.Repeat("x", 120)); ok {
		t.Fatal("denied tool must be rejected")
	}
	// Allowlist overrides denylist semantics entirely.
	p.AllowTools = map[string]struct{}{"task_get": {}}
	if _, ok := p.Admit("task_create", strings.Repeat("x", 120)); ok {
		t.Fatal("tool outside allowlist must be rejected")
	}
	// Force overrides everything but still clips.
	p2 := DefaultWritePolicy()
	p2.Force = true
	txt, ok := p2.Admit("mmu_status", strings.Repeat("y", DefaultMaxPageChars+500))
	if !ok || len([]rune(txt)) != DefaultMaxPageChars {
		t.Fatalf("force must admit clipped: ok=%v len=%d", ok, len([]rune(txt)))
	}
	// Oversized non-forced: truncated, not dropped.
	txt, ok = p.Admit("task_get", strings.Repeat("z", DefaultMaxPageChars+500))
	if !ok || len([]rune(txt)) != DefaultMaxPageChars {
		t.Fatalf("oversize must clip: ok=%v len=%d", ok, len([]rune(txt)))
	}
}

func TestWritePathAsyncLandsInStore(t *testing.T) {
	w, emb := writePathSetup(t, 0, DefaultWritePolicy())
	ctx := context.Background()

	if !w.Submit(toolPage("tool-r1", "task_get", strings.Repeat("result body ", 20))) {
		t.Fatal("submit must admit")
	}
	// Async: the page appears in the collection without the caller
	// waiting for an embed+upsert round trip (poll, bounded).
	deadline := time.Now().Add(5 * time.Second)
	for {
		pages, err := w.store.GetPages(ctx, Filter{Keys: []string{"tool-r1"}}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(pages) == 1 {
			if pages[0].Tool != "task_get" || pages[0].Source != SourceTool {
				t.Fatalf("page payload: %+v", pages[0])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("page never landed in the store")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if len(emb.got) != 1 {
		t.Fatalf("embedder texts: %d", len(emb.got))
	}
	m := w.Metrics().Snapshot()
	if m["write_written"] != 1 || m["write_dropped"] != 0 || m["write_failed"] != 0 {
		t.Fatalf("metrics: %v", m)
	}
}

func TestWritePathSubmitDoesNotBlock(t *testing.T) {
	// Queue depth 1, worker busy (nothing drains while queue full since
	// we do not run a consumer here — Stop will drain). Submits beyond
	// depth must return immediately with drops counted.
	s, _ := newTestStore(t)
	emb := &fakeEmbedder{}
	w := NewWritePath(s, emb, "", 1, DefaultWritePolicy())
	// Do NOT Start: queue never drains.
	deadline := time.Now().Add(2 * time.Second)
	for i := 0; i < 50; i++ {
		start := time.Now()
		w.Submit(toolPage(fmt.Sprintf("tool-r%d", i), "task_get", strings.Repeat("b", 100)))
		if d := time.Since(start); d > 50*time.Millisecond {
			t.Fatalf("submit blocked for %v on iteration %d", d, i)
		}
		if time.Now().After(deadline) {
			t.Fatal("test loop overran")
		}
	}
	if w.Metrics().Dropped.Load() == 0 {
		t.Fatal("overflow must count drops")
	}
	// Stopping an unstarted path must not hang (close of empty queue).
	w.Stop()
}

func TestWritePathFailedEmbedCounted(t *testing.T) {
	s, _ := newTestStore(t)
	w := NewWritePath(s, brokenEmbedder{}, "", 4, DefaultWritePolicy())
	w.Start()
	t.Cleanup(w.Stop)
	w.Submit(toolPage("tool-r9", "task_get", strings.Repeat("b", 100)))
	deadline := time.Now().Add(5 * time.Second)
	for w.Metrics().Failed.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("failed embed never counted")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if w.Metrics().Written.Load() != 0 {
		t.Fatal("nothing may be written on failure")
	}
}

type brokenEmbedder struct{}

func (brokenEmbedder) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, fmt.Errorf("ollama is down")
}

// BenchmarkWritePathSubmitLatency is the AC-1 evidence: the submit
// cost is policy + channel send — nanoseconds, no embed, no I/O.
func BenchmarkWritePathSubmitLatency(b *testing.B) {
	s, _ := newTestStoreB(b)
	emb := &fakeEmbedder{}
	w := NewWritePath(s, emb, "", 64, DefaultWritePolicy())
	w.Start()
	defer w.Stop()
	p := toolPage("tool-bench", "task_get", strings.Repeat("b", 200))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.Submit(p)
	}
}

// newTestStore(nil) is not valid for benchmarks (no *testing.T); shim.
func newTestStoreB(b *testing.B) (*Store, *fakeStore) {
	fs := newFakeStore()
	return newStoreWith(Config{QdrantURL: "fake://qdrant", Instance: "it", Collection: "mmu_it", Dim: 8}, fs), fs
}
