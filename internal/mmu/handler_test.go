package mmu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"viktor/internal/client"
)

// fakeVikunja is a minimal Vikunja API double: find-or-create project,
// find-or-create label, create task with body capture.
type fakeVikunja struct {
	mu        sync.Mutex
	projects  []map[string]any
	labels    []map[string]any
	tasks     []map[string]any // created fault tasks
	projectID int
	labelID   int
	nextID    int
}

func newFakeVikunja(t *testing.T) (*fakeVikunja, *client.Client) {
	t.Helper()
	f := &fakeVikunja{projectID: 77, labelID: 9, nextID: 500}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/projects", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodPost {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["id"] = float64(f.projectID) // deterministic id: task route below is bound to it
			f.projects = append(f.projects, body)
			writeJSON(w, body)
			return
		}
		// Honor pagination: empty second page terminates the listing.
		if r.URL.Query().Get("page") == "2" {
			writeJSON(w, []map[string]any{})
			return
		}
		writeJSON(w, f.projects)
	})
	mux.HandleFunc("/api/v2/labels", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodPost {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["id"] = float64(f.labelID)
			f.labels = append(f.labels, body)
			writeJSON(w, body)
			return
		}
		writeJSON(w, f.labels)
	})
	mux.HandleFunc("/api/v2/projects/77/tasks", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method != http.MethodPost {
			// Honor pagination: empty second page terminates the listing.
			if r.URL.Query().Get("page") == "2" {
				writeJSON(w, []map[string]any{})
				return
			}
			writeJSON(w, f.tasks)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.nextID++
		body["id"] = float64(f.nextID)
		f.tasks = append(f.tasks, body)
		writeJSON(w, body)
	})
	mux.HandleFunc("/api/v2/tasks/", func(w http.ResponseWriter, r *http.Request) {
		var id int
		fmt.Sscanf(r.URL.Path, "/api/v2/tasks/%d", &id)
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, task := range f.tasks {
			if int(task["id"].(float64)) != id {
				continue
			}
			if r.Method == http.MethodGet {
				writeJSON(w, task)
				return
			}
			if r.Method == http.MethodPut {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if d, ok := body["description"]; ok {
					task["description"] = d
				}
				writeJSON(w, task)
				return
			}
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, client.New(srv.URL, "test-token", 5*time.Second)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func handlerSetup(t *testing.T) (*FaultHandler, *fakeVikunja, *fakeStore, *Store, *PageRegistry) {
	t.Helper()
	reg, _ := openRegistry(t)
	s, fs := newTestStore(t)
	f, api := newFakeVikunja(t)
	d := NewFaultDetector(reg)
	tiers := NewTierOps(s)
	j := NewFaultJournal(api, "")
	h := NewFaultHandler(d, tiers, j, nil)
	return h, f, fs, s, reg
}

func TestFaultHandlerPinsAndJournals(t *testing.T) {
	h, f, fs, s, reg := handlerSetup(t)
	ctx := context.Background()

	// Seed the page in the collection, then access → evict → access.
	vec := make([]float32, 8)
	if err := s.UpsertPages(ctx, [][]float32{vec}, page("task-44", TierCold)); err != nil {
		t.Fatal(err)
	}
	if _, fault, err := h.OnAccess(ctx, "ses_1", "task-44", "task_get", 42); err != nil || fault {
		t.Fatalf("first access must not fault: %v (%v)", fault, err)
	}
	if err := reg.MarkPageState(ctx, "ses_1", "task-44", StateEvicted); err != nil {
		t.Fatal(err)
	}

	ev, fault, err := h.OnAccess(ctx, "ses_1", "task-44", "task_get", 42)
	if err != nil || !fault {
		t.Fatalf("fault expected: %v (%v)", fault, err)
	}
	if ev.PageKey != "task-44" || ev.ActiveTask != 42 {
		t.Fatalf("event: %+v", ev)
	}

	// Auto-pin: the page is pinned in the collection (fault-driven
	// pinning).
	pages, err := fs.ScrollByFilter(ctx, "mmu_it", nil, 10)
	if err != nil || len(pages) != 1 {
		t.Fatalf("pages after fault: %d (%v)", len(pages), err)
	}
	if tier, _ := pages[0].Payload[pkTier].(string); tier != string(TierPinned) {
		t.Fatalf("auto-pin: tier %s, want pinned", tier)
	}

	// Journal: exactly one task in the fake Vikunja with fault label
	// and full context.
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.tasks) != 1 {
		t.Fatalf("fault tasks: %d, want 1", len(f.tasks))
	}
	task := f.tasks[0]
	if str(task["title"]) != "page fault: task-44 · session ses_1" {
		t.Fatalf("task title: %q", str(task["title"]))
	}
	desc, _ := task["description"].(string)
	for _, want := range []string{"task-44", "ses_1", "task_get", "42"} {
		if !containsStr([]string{desc}, want) && !containsIn(desc, want) {
			t.Fatalf("description missing %q: %q", want, desc)
		}
	}
	labels, _ := task["labels"].([]any)
	if len(labels) != 1 {
		t.Fatalf("labels: %v", labels)
	}
	lbl, _ := labels[0].(map[string]any)
	if str(lbl["title"]) != LabelFault {
		t.Fatalf("label: %v", lbl)
	}

	// Idempotency: repeated accesses journal nothing more.
	f.mu.Unlock()
	_, _, _ = h.OnAccess(ctx, "ses_1", "task-44", "task_get", 42)
	f.mu.Lock()
	if len(f.tasks) != 1 {
		t.Fatalf("post-fault access journaled again: %d tasks", len(f.tasks))
	}
}

func containsIn(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestFaultHandlerSideEffectsBestEffort(t *testing.T) {
	// Journal nil (feature off) and tiers nil: detection still works
	// and never errors on the fault path.
	reg, _ := openRegistry(t)
	d := NewFaultDetector(reg)
	h := NewFaultHandler(d, nil, nil, nil)
	ctx := context.Background()
	_, _, _ = h.OnAccess(ctx, "s", "task-1", "t", 0)
	if err := reg.MarkPageState(ctx, "s", "task-1", StateEvicted); err != nil {
		t.Fatal(err)
	}
	if _, fault, err := h.OnAccess(ctx, "s", "task-1", "t", 0); err != nil || !fault {
		t.Fatalf("fault with side effects off: %v (%v)", fault, err)
	}
}

func TestFaultTaskTitleFormat(t *testing.T) {
	got := FaultTaskTitle(FaultEvent{PageKey: "task-44", SessionID: "ses_1"})
	if got != "page fault: task-44 · session ses_1" {
		t.Fatalf("title: %q", got)
	}
}

func TestFormatActiveTask(t *testing.T) {
	if formatActiveTask(0) != "—" {
		t.Fatal("zero active task must render a dash")
	}
	if formatActiveTask(42) != "42" {
		t.Fatal("format")
	}
}
