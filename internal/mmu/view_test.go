package mmu

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"viktor/internal/client"
)

func viewSetup(t *testing.T) (*WorkingSetView, *fakeVikunja, *client.Client, *PageRegistry) {
	t.Helper()
	f, api := newFakeVikunja(t)
	reg, _ := openRegistry(t)
	return NewWorkingSetView(api, ""), f, api, reg
}

// syncView is the card's update flow: read the store, push to the view.
func syncView(ctx context.Context, v *WorkingSetView, reg *PageRegistry, sessionID string) error {
	entries, err := reg.WorkingSet(ctx, sessionID)
	if err != nil {
		return err
	}
	return v.Sync(ctx, sessionID, entries)
}

func TestViewMirrorsStore(t *testing.T) {
	v, f, _, reg := viewSetup(t)
	ctx := context.Background()

	// Store mutations, then sync: the tracker must match the store.
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-45", ReasonManual)
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	if err := syncView(ctx, v, reg, "ses_1"); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	if len(f.tasks) != 1 {
		t.Fatalf("vitrine tasks: %d, want 1", len(f.tasks))
	}
	task := f.tasks[0]
	f.mu.Unlock()

	if str(task["title"]) != "working set: session ses_1" {
		t.Fatalf("title: %q", str(task["title"]))
	}
	desc := str(task["description"])
	if !strings.Contains(desc, viewMarkerOpen+" size=2") {
		t.Fatalf("size header missing: %q", desc)
	}
	// Rows sorted by page key, with reason.
	for _, want := range []string{"- task-44 (fault,", "- task-45 (manual,"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("row %q missing: %q", want, desc)
		}
	}
	labels, _ := task["labels"].([]any)
	if len(labels) != 1 || str(labels[0].(map[string]any)["title"]) != LabelWorkingSet {
		t.Fatalf("labels: %v", labels)
	}

	// Store shrinks; the vitrine follows on the next sync.
	_ = reg.RemoveFromWorkingSet(ctx, "ses_1", "task-44")
	if err := syncView(ctx, v, reg, "ses_1"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	desc = str(f.tasks[0]["description"])
	f.mu.Unlock()
	if !strings.Contains(desc, "size=1") || strings.Contains(desc, "task-44") {
		t.Fatalf("stale vitrine: %q", desc)
	}
}

func TestViewSyncIdempotentAndPreservesForeignContent(t *testing.T) {
	v, f, api, reg := viewSetup(t)
	ctx := context.Background()
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	if err := syncView(ctx, v, reg, "ses_1"); err != nil {
		t.Fatal(err)
	}

	// Foreign content lands outside the machine block (e.g. a human
	// annotated the vitrine task).
	f.mu.Lock()
	task := f.tasks[0]
	f.mu.Unlock()
	id := int(asInt64(task["id"]))
	foreign := str(task["description"]) + "\nHuman note: keep an eye on task-44."
	var out map[string]any
	if err := api.UpdateTask(ctx, id, map[string]any{"description": foreign}, &out); err != nil {
		t.Fatal(err)
	}

	// A sync that changes nothing must not write; one that changes the
	// set must keep the foreign note verbatim.
	if err := syncView(ctx, v, reg, "ses_1"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	writes := len(f.tasks)
	desc := str(f.tasks[0]["description"])
	f.mu.Unlock()
	if writes != 1 {
		t.Fatalf("idempotent sync rewrote the task: %d creates", writes)
	}
	if !strings.Contains(desc, "Human note") {
		t.Fatalf("foreign content lost: %q", desc)
	}

	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-45", ReasonManual)
	if err := syncView(ctx, v, reg, "ses_1"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	desc = str(f.tasks[0]["description"])
	f.mu.Unlock()
	if !strings.Contains(desc, "Human note") {
		t.Fatalf("foreign content lost on change: %q", desc)
	}
	if !strings.Contains(desc, "task-45") {
		t.Fatalf("update missing: %q", desc)
	}
	if strings.Count(desc, viewMarkerOpen) != 1 {
		t.Fatalf("block duplicated: %q", desc)
	}
}

func TestViewTruncatedBlockRebuilt(t *testing.T) {
	// A truncated write (marker without close) must not wedge the view.
	rebuilt := replaceViewBlock("note\n"+viewMarkerOpen+" size=1", viewBlock(nil))
	if !strings.Contains(rebuilt, viewMarkerClose) || strings.HasPrefix(rebuilt, viewMarkerOpen) {
		t.Fatalf("rebuild failed: %q", rebuilt)
	}
	if !strings.Contains(rebuilt, "note") {
		t.Fatalf("foreign prefix lost: %q", rebuilt)
	}
}

func TestViewPerSessionTasks(t *testing.T) {
	v, f, _, reg := viewSetup(t)
	ctx := context.Background()
	_ = reg.AddToWorkingSet(ctx, "ses_1", "task-44", ReasonFault)
	_ = reg.AddToWorkingSet(ctx, "ses_2", "task-45", ReasonPin)
	if err := syncView(ctx, v, reg, "ses_1"); err != nil {
		t.Fatal(err)
	}
	if err := syncView(ctx, v, reg, "ses_2"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	titles := map[string]bool{}
	for _, task := range f.tasks {
		titles[str(task["title"])] = true
	}
	if len(f.tasks) != 2 || !titles["working set: session ses_1"] || !titles["working set: session ses_2"] {
		t.Fatalf("per-session tasks: %v", titles)
	}
}

func TestViewValidation(t *testing.T) {
	v, _, _, _ := viewSetup(t)
	ctx := context.Background()
	if err := v.Sync(ctx, "", nil); err == nil {
		t.Fatal("empty session must fail")
	}
	var nilV *WorkingSetView
	if err := nilV.Sync(ctx, "s", nil); err == nil {
		t.Fatal("view without api must fail")
	}
	if ViewTaskTitle("ses_9") != fmt.Sprintf("working set: session %s", "ses_9") {
		t.Fatal("title format")
	}
}
