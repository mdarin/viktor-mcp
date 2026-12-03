package mmu

import (
	"context"
	"testing"

	"viktor/internal/memory"
)

// fakeEmbedder records texts and returns fixed vectors.
type fakeEmbedder struct {
	got   []string
	model string
}

func (f *fakeEmbedder) Embed(_ context.Context, model string, texts []string) ([][]float32, error) {
	f.got = append(f.got, texts...)
	f.model = model
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = make([]float32, 8)
	}
	return out, nil
}

func newTestPipeline(t *testing.T) (*Pipeline, *fakeStore, *fakeEmbedder) {
	t.Helper()
	s, fs := newTestStore(t)
	emb := &fakeEmbedder{}
	return NewPipeline(s, emb, "bge-m3"), fs, emb
}

func testTask(id int64, title, desc string) memory.Task {
	return memory.Task{
		ID:          id,
		ProjectID:   8,
		Title:       title,
		Description: desc,
		Labels:      []memory.Label{{ID: 5, Title: "mmu"}},
	}
}

func TestTaskTextDeterministic(t *testing.T) {
	task := testTask(44, "mmu: pipeline", "do the thing")
	a := TaskText(task)
	if a != TaskText(task) {
		t.Fatal("task text must be deterministic")
	}
	if want := "mmu: pipeline\nlabels: mmu\n\ndo the thing"; a != want {
		t.Fatalf("TaskText = %q, want %q", a, want)
	}
	// Empty labels and description must not add blank sections.
	bare := TaskText(memory.Task{ID: 1, Title: "t"})
	if bare != "t" {
		t.Fatalf("bare TaskText = %q", bare)
	}
}

func TestPageFromTask(t *testing.T) {
	pg := PageFromTask(testTask(44, "t", "d"), "ses_1")
	if pg.Key != "task-44" || pg.TaskID != 44 || pg.Source != SourceTask || pg.Tier != TierCold {
		t.Fatalf("page shape: %+v", pg)
	}
	if pg.SessionID != "ses_1" {
		t.Fatalf("session: %q", pg.SessionID)
	}
	if TaskKey(1663) != "task-1663" {
		t.Fatal("TaskKey shape")
	}
}

func TestUpsertTaskPagesEmbedsAndStores(t *testing.T) {
	p, fs, emb := newTestPipeline(t)
	ctx := context.Background()
	err := p.UpsertTaskPages(ctx, "ses_1", testTask(44, "mmu pipeline", "x"), testTask(45, "second", ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(emb.got) != 2 || emb.model != "bge-m3" {
		t.Fatalf("embedder got %d texts (model %s)", len(emb.got), emb.model)
	}
	got, err := p.GetTaskPages(ctx, 44, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("by task_id: %d pages (%v)", len(got), err)
	}
	if got[0].Key != "task-44" || got[0].Tier != TierCold {
		t.Fatalf("stored page: %+v", got[0])
	}
	// Both tasks visible via session filter.
	if got, _ := p.store.GetPages(ctx, Filter{SessionID: "ses_1"}, 0); len(got) != 2 {
		t.Fatalf("session pages: %d", len(got))
	}
	_ = fs
}

func TestUpsertTaskPagesValidation(t *testing.T) {
	p, _, _ := newTestPipeline(t)
	ctx := context.Background()
	if err := p.UpsertTaskPages(ctx, "ses_1"); err != nil {
		t.Fatalf("empty batch must be a no-op, got %v", err)
	}
	if err := p.UpsertTaskPages(ctx, "ses_1", memory.Task{Title: "no id"}); err == nil {
		t.Fatal("task without id must fail")
	}
	// Not-configured store degrades, not errors.
	noCfg := NewPipeline(NewStore(Config{}), &fakeEmbedder{}, "")
	if err := noCfg.UpsertTaskPages(ctx, "ses_1", testTask(44, "t", "")); err == nil {
		t.Fatal("unconfigured store must error")
	}
	// Nil embedder.
	pNil := NewPipeline(func() *Store { s, _ := newTestStore(t); return s }(), nil, "")
	if err := pNil.UpsertTaskPages(ctx, "ses_1", testTask(44, "t", "")); err == nil {
		t.Fatal("nil embedder must fail")
	}
}

func TestNewPipelineDefaultModel(t *testing.T) {
	s, _ := newTestStore(t)
	p := NewPipeline(s, &fakeEmbedder{}, "")
	if p.model != "bge-m3" {
		t.Fatalf("default model: %q", p.model)
	}
}
