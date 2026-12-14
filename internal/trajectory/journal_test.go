package trajectory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"viktor/internal/client"
)

// fakeVikunja is a minimal tracker: projects, labels, tasks, comments —
// just enough for the journal paths.
type fakeVikunja struct {
	mu        sync.Mutex
	projects  []map[string]any
	labels    []map[string]any
	tasks     map[int]map[string]any
	comments  map[int][]string
	nextTask  int
	createOps int
}

func newFakeVikunja() *fakeVikunja {
	return &fakeVikunja{
		tasks:    map[int]map[string]any{},
		comments: map[int][]string{},
		nextTask: 100,
	}
}

func (f *fakeVikunja) serve(t *testing.T) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/projects":
			_ = json.NewEncoder(w).Encode(f.projects)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/projects":
			f.projects = append(f.projects, map[string]any{"id": float64(5), "title": "viktor-trajectory-drifts"})
			_ = json.NewEncoder(w).Encode(f.projects[len(f.projects)-1])
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/labels":
			_ = json.NewEncoder(w).Encode(f.labels)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/labels":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.labels = append(f.labels, map[string]any{"id": float64(9), "title": body["title"]})
			_ = json.NewEncoder(w).Encode(f.labels[len(f.labels)-1])
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2/projects/5/tasks"):
			// Respect pagination: page 2+ is empty, or the client's
			// list loop never terminates.
			if r.URL.Query().Get("page") == "" || r.URL.Query().Get("page") == "1" {
				out := []map[string]any{}
				for _, tk := range f.tasks {
					out = append(out, tk)
				}
				_ = json.NewEncoder(w).Encode(out)
			} else {
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/projects/5/tasks":
			f.createOps++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.nextTask++
			body["id"] = float64(f.nextTask)
			f.tasks[f.nextTask] = body
			_ = json.NewEncoder(w).Encode(body)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/tasks/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			id := 0
			_, _ = fmtSscan(r.URL.Path, &id)
			if tk, ok := f.tasks[id]; ok {
				for k, v := range body {
					tk[k] = v
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v2/tasks/") && strings.HasSuffix(r.URL.Path, "/comments"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			id := 0
			_, _ = fmtSscan(r.URL.Path, &id)
			f.comments[id] = append(f.comments[id], body["comment"].(string))
			_ = json.NewEncoder(w).Encode(map[string]any{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return client.New(srv.URL, "test", 10*time.Second)
}

// fmtSscan extracts the task id from /api/v2/tasks/<id>... paths.
func fmtSscan(path string, id *int) (int, error) {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	for i, s := range seg {
		if s == "tasks" && i+1 < len(seg) {
			n := 0
			for _, c := range seg[i+1] {
				if c < '0' || c > '9' {
					break
				}
				n = n*10 + int(c-'0')
			}
			*id = n
			return 1, nil
		}
	}
	return 0, nil
}

func TestRecordDriftDedup(t *testing.T) {
	f := newFakeVikunja()
	j := NewJournal(f.serve(t), "")
	ctx := context.Background()

	e := DriftEvent{Kind: "epic", TaskID: 42, EpicID: 42, Semantic: 0.31, Exact: 0.04,
		Missed: []string{"b anchor", "a anchor"}, Reason: "drift: semantic below threshold"}

	id1, occ1, err := j.RecordDrift(ctx, e)
	if err != nil || occ1 != 1 {
		t.Fatalf("first record: id=%d occ=%d err=%v", id1, occ1, err)
	}

	// Same drift again → the SAME entry, occurrence counter bumps.
	id2, occ2, err := j.RecordDrift(ctx, e)
	if err != nil {
		t.Fatalf("repeat record: %v", err)
	}
	if id2 != id1 || occ2 != 2 {
		t.Fatalf("dedup failed: id %d→%d, occ %d→%d", id1, id2, occ1, occ2)
	}
	if f.createOps != 1 {
		t.Fatalf("repeat drift must not create a task: createOps=%d", f.createOps)
	}
	desc, _ := f.tasks[int(id1)]["description"].(string)
	if !strings.Contains(desc, "occurrences: 2") {
		t.Fatalf("occurrence counter not bumped: %q", desc)
	}
	if len(f.comments[int(id1)]) != 1 || !strings.Contains(f.comments[int(id1)][0], "occurrence 2") {
		t.Fatalf("occurrence comment missing: %v", f.comments[int(id1)])
	}

	// A different drift (other task) gets its own entry.
	_, occ3, err := j.RecordDrift(ctx, DriftEvent{Kind: "step", TaskID: 43, EpicID: 42, Semantic: 0.2, Missed: []string{"x"}})
	if err != nil || occ3 != 1 {
		t.Fatalf("different drift: occ=%d err=%v", occ3, err)
	}
	if f.createOps != 2 {
		t.Fatalf("distinct drifts must have distinct entries: createOps=%d", f.createOps)
	}
}

func TestEpicSummaryFirstOccurrenceOnly(t *testing.T) {
	f := newFakeVikunja()
	j := NewJournal(f.serve(t), "")
	ctx := context.Background()
	e := DriftEvent{Kind: "epic", TaskID: 42, EpicID: 42, Semantic: 0.3, Missed: []string{"anchor one"}}

	if _, occ, err := j.RecordDrift(ctx, e); err != nil || occ != 1 {
		t.Fatalf("record: %v", err)
	}
	if err := j.EpicSummary(ctx, e, 1); err != nil {
		t.Fatalf("epic summary: %v", err)
	}
	if len(f.comments[42]) != 1 || !strings.Contains(f.comments[42][0], "anchor one") {
		t.Fatalf("first occurrence must summarize on the epic card: %v", f.comments[42])
	}

	// Repeat: journal entry only — the epic card stays clean.
	if _, occ, err := j.RecordDrift(ctx, e); err != nil || occ != 2 {
		t.Fatalf("repeat record: %v", err)
	}
	if err := j.EpicSummary(ctx, e, 2); err != nil {
		t.Fatalf("epic summary repeat: %v", err)
	}
	if len(f.comments[42]) != 1 {
		t.Fatalf("epic card must not be spammed on repeats: %v", f.comments[42])
	}
	if len(f.comments[int(0)]) != 0 {
		t.Fatal("unreachable")
	}
}

func TestOccurrencesParsing(t *testing.T) {
	desc := "header\n\n- occurrences: 7\n- reason: x\n"
	if got := occurrences(desc); got != 7 {
		t.Fatalf("occurrences = %d, want 7", got)
	}
	if got := occurrences("no counter"); got != 1 {
		t.Fatalf("default occurrences = %d, want 1", got)
	}
}
