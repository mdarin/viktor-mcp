package mmu

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestEstimateRecoveryCostFormula(t *testing.T) {
	// Documented formula: base[source] × (1 + runes/4000).
	cases := []struct {
		p    Page
		want float64
	}{
		{Page{Source: SourceTask, Text: strings.Repeat("x", 4000)}, 2.0},
		{Page{Source: SourceTask, Text: ""}, 1.0},
		{Page{Source: SourceTool, Text: strings.Repeat("x", 2000)}, 4.5},
		{Page{Source: SourceThought, Text: strings.Repeat("x", 8000)}, 18.0},
		{Page{Source: SourceKind("weird"), Text: strings.Repeat("x", 4000)}, 6.0}, // fallback base
	}
	for _, c := range cases {
		if got := EstimateRecoveryCost(c.p); got != c.want {
			t.Fatalf("cost(%v, %d runes) = %v, want %v", c.p.Source, len(c.p.Text), got, c.want)
		}
	}
	// Monotonic in size within a source.
	small := EstimateRecoveryCost(Page{Source: SourceTool, Text: "ab"})
	big := EstimateRecoveryCost(Page{Source: SourceTool, Text: strings.Repeat("ab", 3000)})
	if big <= small {
		t.Fatalf("cost must grow with size: %v vs %v", small, big)
	}
	// And in restore depth across sources of equal size.
	task := EstimateRecoveryCost(Page{Source: SourceTask, Text: "text"})
	tool := EstimateRecoveryCost(Page{Source: SourceTool, Text: "text"})
	thought := EstimateRecoveryCost(Page{Source: SourceThought, Text: "text"})
	if !(task < tool && tool < thought) {
		t.Fatalf("depth order broken: %v %v %v", task, tool, thought)
	}
}

func TestWithRecoveryCostFirstWriteWins(t *testing.T) {
	// Empty → filled deterministically.
	p := WithRecoveryCost(Page{Source: SourceTask, Text: "body"})
	if p.RecoveryCost != EstimateRecoveryCost(Page{Source: SourceTask, Text: "body"}) {
		t.Fatalf("fill: %v", p.RecoveryCost)
	}
	// Already set → preserved (a materialized page's cost is a fact).
	p2 := WithRecoveryCost(Page{Source: SourceTask, Text: "body", RecoveryCost: 99})
	if p2.RecoveryCost != 99 {
		t.Fatalf("first-write-wins broken: %v", p2.RecoveryCost)
	}
}

func TestPipelinesFillRecoveryCost(t *testing.T) {
	// MMU-1.3 path: task pages.
	task := PageFromTask(testTask(44, "title", strings.Repeat("desc ", 1000)), "ses_1")
	if task.RecoveryCost <= 0 {
		t.Fatalf("task page cost not filled: %v", task.RecoveryCost)
	}
	// MMU-5.1 path: tool-result pages through the write path.
	w, emb := writePathSetup(t, 0, DefaultWritePolicy())
	w.Submit(toolPage("tool-c1", "task_get", strings.Repeat("result ", 200)))
	deadline := 250
	for i := 0; i < deadline; i++ {
		pages, err := w.store.GetPages(context.Background(), Filter{Keys: []string{"tool-c1"}}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(pages) == 1 {
			if pages[0].RecoveryCost <= 0 {
				t.Fatalf("tool page cost not filled: %+v", pages[0])
			}
			// Tool base (3.0) with ~1400 runes: strictly above the
			// same-size task page — depth is priced in.
			if pages[0].RecoveryCost <= task.RecoveryCost {
				t.Fatalf("tool page must cost more than task page: %v vs %v",
					pages[0].RecoveryCost, task.RecoveryCost)
			}
			break
		}
		if i == deadline-1 {
			t.Fatal("page never landed")
		}
		time.Sleep(2 * time.Millisecond)
	}
	_ = emb
}
