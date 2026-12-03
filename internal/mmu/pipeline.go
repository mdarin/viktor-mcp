package mmu

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"viktor/internal/memory"
)

// Pipeline turns Vikunja tasks into semantic pages (SEMANTIC-MMC stage
// 1, card MMU-1.3): the task is rendered to a canonical text, embedded
// via the configured Embedder (locally: Ollama bge-m3 — same deployment
// as memory, ADR 0005) and upserted into the mmu collection with the
// task_id join-key, so retrieval by filter mirrors the memory layer.
type Pipeline struct {
	store *Store
	emb   memory.Embedder
	model string
}

// NewPipeline wires a pipeline; emb may be a *memory.OllamaClient or a
// test fake. Empty model falls back to bge-m3 (the memory default).
func NewPipeline(s *Store, emb memory.Embedder, model string) *Pipeline {
	if model == "" {
		model = "bge-m3"
	}
	return &Pipeline{store: s, emb: emb, model: model}
}

// TaskText renders the canonical page text for a task: the title first
// (highest signal), then labels and the description. Deterministic —
// the same task always embeds to the same vector.
func TaskText(task memory.Task) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(task.Title))
	if len(task.Labels) > 0 {
		names := make([]string, 0, len(task.Labels))
		for _, l := range task.Labels {
			if strings.TrimSpace(l.Title) != "" {
				names = append(names, strings.TrimSpace(l.Title))
			}
		}
		if len(names) > 0 {
			b.WriteString("\nlabels: ")
			b.WriteString(strings.Join(names, ", "))
		}
	}
	if desc := strings.TrimSpace(task.Description); desc != "" {
		b.WriteString("\n\n")
		b.WriteString(desc)
	}
	return b.String()
}

// PageFromTask builds the page for a task: key "task-<id>", source
// task, tier cold (the resting state; tier ops promote it — MMU-1.2).
// session pins the page to one agent session; task_id is the join-key
// back to the tracker (ADR 0003 convention).
func PageFromTask(task memory.Task, session string) Page {
	return WithRecoveryCost(Page{
		Key:       TaskKey(task.ID),
		Text:      TaskText(task),
		TaskID:    task.ID,
		SessionID: session,
		Tier:      TierCold,
		Source:    SourceTask,
	})
}

// TaskKey is the stable page key for a task id.
func TaskKey(taskID int64) string {
	return fmt.Sprintf("task-%d", taskID)
}

// UpsertTaskPages embeds and writes one page per task. Embedding is a
// single batched call; the store call re-ensures the collection, so the
// first page creation provisions it.
func (p *Pipeline) UpsertTaskPages(ctx context.Context, session string, tasks ...memory.Task) error {
	if p.store.cfg.QdrantURL == "" {
		return ErrNotConfigured
	}
	if len(tasks) == 0 {
		return nil
	}
	if p.emb == nil {
		return fmt.Errorf("mmu: pipeline has no embedder")
	}
	pages := make([]Page, 0, len(tasks))
	texts := make([]string, 0, len(tasks))
	for _, task := range tasks {
		if task.ID == 0 {
			return fmt.Errorf("mmu: task without id (title %q)", task.Title)
		}
		pages = append(pages, PageFromTask(task, session))
		texts = append(texts, pages[len(pages)-1].Text)
	}
	vectors, err := p.emb.Embed(ctx, p.model, texts)
	if err != nil {
		return fmt.Errorf("mmu: embed %d task pages: %w", len(texts), err)
	}
	return p.store.UpsertPages(ctx, vectors, pages...)
}

// GetTaskPages returns the pages bound to a task, newest-first when
// several sessions hold copies. limit <= 0 means 100.
func (p *Pipeline) GetTaskPages(ctx context.Context, taskID int64, limit int) ([]Page, error) {
	pages, err := p.store.GetPages(ctx, Filter{TaskID: taskID}, limit)
	if err != nil {
		return nil, err
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].SessionID < pages[j].SessionID })
	return pages, nil
}
