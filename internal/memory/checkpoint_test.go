package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// failBatchEmbedder падает на n-м не-probe вызове Embed (1-based);
// successTexts считает тексты успешных вызовов — контроль того, какие
// чанки реально ушли в эмбеддер.
type failBatchEmbedder struct {
	fakeEmbedder
	failOn       int
	n            int
	successTexts int
}

func (e *failBatchEmbedder) Embed(ctx context.Context, model string, texts []string) ([][]float32, error) {
	if len(texts) == 1 && texts[0] == probeText {
		return [][]float32{make([]float32, e.dim)}, nil
	}
	e.n++
	if e.n == e.failOn {
		return nil, errors.New("embed boom")
	}
	e.successTexts += len(texts)
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, e.dim)
	}
	return out, nil
}

// TestSync_CheckpointsHashesAfterEachBatch: успех каждого батча
// персистится сразу (карточка #8) — падение на следующем батче не
// теряет уже проэмбедженную работу, следующий тик пропустит её по хэшам.
func TestSync_CheckpointsHashesAfterEachBatch(t *testing.T) {
	var tasks []Task
	for i := 1; i <= 9; i++ {
		tasks = append(tasks, Task{
			ID:          int64(i),
			Title:       "t",
			Description: strings.Repeat("x", 3900),
			Updated:     "2026-12-06T00:00:00Z",
		})
	}
	src := &fakeSource{tasks: tasks}
	emb := &failBatchEmbedder{fakeEmbedder: fakeEmbedder{dim: 4}, failOn: 2}
	st := newFakeStore()
	st.exists = true
	st.dim = 4
	ix, sp := newTestIndexer(t, src, emb, st, nil)

	if _, err := ix.Sync(context.Background()); err == nil {
		t.Fatal("Sync должен был упасть на втором батче")
	}
	if emb.successTexts != 4 {
		t.Fatalf("до падения проэмбеджено %d текстов, want 4 (первый батч)", emb.successTexts)
	}

	// Первый батч (4 чанка по ~3900 симв. = 15600 <= 16000) зачекпойнен.
	state, err := loadState(sp)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Hashes) != 4 {
		t.Fatalf("после падения сохранено %d хэшей, want 4 (первый батч)", len(state.Hashes))
	}
	for i := 1; i <= 4; i++ {
		if _, ok := state.Hashes[fmt.Sprintf("task-%d", i)]; !ok {
			t.Fatalf("хэш задачи %d не сохранён", i)
		}
	}

	// Повторный тик с тем же эмбеддером (теперь не падает): пропускает
	// сохранённые 4 чанка и доэмбедживает остальные 5.
	emb.failOn = 0
	rep, err := ix.Sync(context.Background())
	if err != nil {
		t.Fatalf("повторный Sync: %v", err)
	}
	if rep.Upserted != 5 {
		t.Fatalf("повторный тик проэмбеддил %d, want 5 (9 - 4 сохранённых)", rep.Upserted)
	}
	if emb.successTexts != 9 {
		t.Fatalf("всего проэмбеджено %d текстов, want 9 — сохранённые чанки не должны эмбеддиться повторно", emb.successTexts)
	}
}
