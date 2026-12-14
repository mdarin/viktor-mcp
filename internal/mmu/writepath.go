package mmu

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Embedder turns texts into vectors. Satisfied by
// *memory.OllamaClient (structural — mmu does not import memory,
// ADR 0003's one-way boundary).
type Embedder interface {
	Embed(ctx context.Context, model string, texts []string) ([][]float32, error)
}

// Write-path tuning, fixed in ADR 0005 (§ Динамические страницы).
const (
	// DefaultWriteQueueDepth bounds the async queue: a burst of tool
	// calls must not queue unboundedly; overflow drops (telemetry
	// pattern) and counts, it never blocks the tool path.
	DefaultWriteQueueDepth = 64
	// DefaultMinPageChars skips tiny results — "ok" is not a page.
	DefaultMinPageChars = 80
	// DefaultMaxPageChars truncates huge results into one page's text
	// (the head carries the payload; full text lives in the tool log).
	DefaultMaxPageChars = 4000
)

// DefaultWriteModel is the embedding model (same as memory's bge-m3
// default so vectors are comparable across the two indexes).
const DefaultWriteModel = "bge-m3"

// WritePolicy decides which tool results become pages (ADR 0005,
// card MMU-5.1): size window, tool denylist, per-call flag.
type WritePolicy struct {
	// MinChars/MaxChars: results below MinChars are noise, above
	// MaxChars are truncated to MaxChars (never dropped — the head
	// carries the payload).
	MinChars, MaxChars int
	// DenyTools lists tools whose results are never paged (mutating
	// CRUD confirmations, machine vitrines).
	DenyTools map[string]struct{}
	// AllowTools, when non-empty, inverts selection: only these tools
	// are paged.
	AllowTools map[string]struct{}
	// Force marks the per-call override: the caller saw something
	// worth remembering despite the size/tool rules.
	Force bool
}

// DefaultWritePolicy is the fixed baseline policy.
func DefaultWritePolicy() WritePolicy {
	return WritePolicy{
		MinChars: DefaultMinPageChars,
		MaxChars: DefaultMaxPageChars,
		DenyTools: map[string]struct{}{
			"mmu_status":        {}, // machine vitrine
			"memory_status":     {},
			"kanban_setup":      {},
			"task_complete":     {}, // one-word confirmations
			"task_set_position": {},
		},
	}
}

// Admit applies the selection policy. The bool is the verdict; the
// string is the (possibly truncated) text to embed.
func (p WritePolicy) Admit(tool, text string) (string, bool) {
	if p.Force {
		return clip(text, p.maxCharsOrDefault()), true
	}
	if _, ok := p.DenyTools[tool]; ok {
		return "", false
	}
	if len(p.AllowTools) > 0 {
		if _, ok := p.AllowTools[tool]; !ok {
			return "", false
		}
	}
	minChars := p.MinChars
	if minChars <= 0 {
		minChars = DefaultMinPageChars
	}
	if len([]rune(text)) < minChars {
		return "", false
	}
	return clip(text, p.maxCharsOrDefault()), true
}

func (p WritePolicy) maxCharsOrDefault() int {
	if p.MaxChars <= 0 {
		return DefaultMaxPageChars
	}
	return p.MaxChars
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// writeJob is one queued page awaiting embed+upsert.
type writeJob struct {
	page Page
	vec  []float32 // pre-computed vector (nil = embed from Text)
}

// WriteMetrics are the write-path counters (dropped must be visible —
// silent loss would corrupt the "honest statistics" stance).
type WriteMetrics struct {
	Accepted atomic.Int64
	Dropped  atomic.Int64
	Failed   atomic.Int64
	Written  atomic.Int64
}

// Snapshot renders the counters for status reports.
func (m *WriteMetrics) Snapshot() map[string]int64 {
	if m == nil {
		return map[string]int64{}
	}
	return map[string]int64{
		"write_accepted": m.Accepted.Load(),
		"write_dropped":  m.Dropped.Load(),
		"write_failed":   m.Failed.Load(),
		"write_written":  m.Written.Load(),
	}
}

// WritePath ingests tool results as pages asynchronously (card
// MMU-5.1): Submit never blocks and never embeds — the single worker
// embeds (Ollama, tens of ms) and upserts in the background. Queue
// overflow drops the job and counts it; the tool path's latency is
// untouched by construction.
type WritePath struct {
	store   *Store
	embed   Embedder
	model   string
	queue   chan writeJob
	policy  WritePolicy
	metrics WriteMetrics
	done    chan struct{}
	exited  chan struct{}
	started sync.Once
	stopped sync.Once
	// startedFlag tells Stop whether the worker was launched (who
	// owns closing the queue and who waits for the exit).
	startedFlag atomic.Bool
}

// NewWritePath wires the pipeline. depth ≤ 0 → DefaultWriteQueueDepth.
func NewWritePath(store *Store, embed Embedder, model string, depth int, policy WritePolicy) *WritePath {
	if depth <= 0 {
		depth = DefaultWriteQueueDepth
	}
	if model == "" {
		model = DefaultWriteModel
	}
	return &WritePath{
		store:  store,
		embed:  embed,
		model:  model,
		queue:  make(chan writeJob, depth),
		policy: policy,
		done:   make(chan struct{}),
		exited: make(chan struct{}),
	}
}

// Start launches the single worker; idempotent.
func (w *WritePath) Start() {
	w.started.Do(func() {
		w.startedFlag.Store(true)
		go w.loop()
	})
}

// Stop drains and shuts the worker down; idempotent. Safe even when
// Start was never called (the "unstarted path must not hang" test).
func (w *WritePath) Stop() {
	w.stopped.Do(func() {
		if w.startedFlag.Load() {
			close(w.queue)
			<-w.exited // worker finished the tail of the queue
		}
		close(w.done)
	})
}

// Metrics exposes the counters.
func (w *WritePath) Metrics() *WriteMetrics { return &w.metrics }

// Submit applies the selection policy and enqueues the page. It is
// the only call on the tool path: policy check (microseconds) + a
// non-blocking channel send. Full queue → drop + counter, never a
// wait (latency AC).
func (w *WritePath) Submit(page Page) bool {
	text, ok := w.policy.Admit(page.Tool, page.Text)
	if !ok {
		return false
	}
	page.Text = text
	page = WithRecoveryCost(page)
	select {
	case w.queue <- writeJob{page: page}:
		w.metrics.Accepted.Add(1)
		return true
	default:
		w.metrics.Dropped.Add(1)
		return false
	}
}

// SubmitVector enqueues a page with a pre-computed vector (no Ollama
// call in the worker) — used by tests and by callers that already
// have embeddings. Skips the text policy (vector presence is the
// explicit intent).
func (w *WritePath) SubmitVector(page Page, vec []float32) bool {
	page = WithRecoveryCost(page)
	select {
	case w.queue <- writeJob{page: page, vec: vec}:
		w.metrics.Accepted.Add(1)
		return true
	default:
		w.metrics.Dropped.Add(1)
		return false
	}
}

// loop is the single worker: embed + upsert, one job at a time so
// Ollama is never hammered by parallel batches. Exited closes when
// the queue is closed and the tail processed.
func (w *WritePath) loop() {
	defer close(w.exited)
	ctx := context.Background()
	for job := range w.queue {
		if err := w.writeOne(ctx, job); err != nil {
			w.metrics.Failed.Add(1)
			slog.WarnContext(ctx, "mmu write path: page dropped after error",
				"page_key", job.page.Key, "err", err)
		}
	}
}

func (w *WritePath) writeOne(ctx context.Context, job writeJob) error {
	vec := job.vec
	if vec == nil {
		vecs, err := w.embed.Embed(ctx, w.model, []string{job.page.Text})
		if err != nil {
			return fmt.Errorf("mmu: write path embed: %w", err)
		}
		if len(vecs) != 1 || len(vecs[0]) == 0 {
			return fmt.Errorf("mmu: write path embed: got %d vectors", len(vecs))
		}
		vec = vecs[0]
	}
	if err := w.store.UpsertPages(ctx, [][]float32{vec}, job.page); err != nil {
		return fmt.Errorf("mmu: write path upsert: %w", err)
	}
	w.metrics.Written.Add(1)
	return nil
}
