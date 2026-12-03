package mmu

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"viktor/internal/client"
)

// TestLiveE2EFaultJournalAndAutoPin is the stage-2 acceptance run
// (card MMU-2.3): eviction → re-request → fault task in the dedicated
// Vikunja project + the page pinned in Qdrant. Gated like the other
// live suites:
//
//	VIKUNJA_URL=… VIKUNJA_TOKEN=… VIKTOR_QDRANT_TEST_URL=… \
//	  go test ./internal/mmu -run TestLiveE2E -v
func TestLiveE2EFaultJournalAndAutoPin(t *testing.T) {
	vURL, vToken := os.Getenv("VIKUNJA_URL"), os.Getenv("VIKUNJA_TOKEN")
	qURL := os.Getenv("VIKTOR_QDRANT_TEST_URL")
	if vURL == "" || vToken == "" || qURL == "" {
		t.Skip("live e2e: set VIKUNJA_URL, VIKUNJA_TOKEN and VIKTOR_QDRANT_TEST_URL")
	}
	ctx := context.Background()

	// Dedicated Qdrant collection for the run.
	coll := fmt.Sprintf("viktor_mmu_live_%d", time.Now().UnixNano())
	apiKey := os.Getenv("VIKTOR_QDRANT_TEST_API_KEY")
	store := NewStore(Config{QdrantURL: qURL, APIKey: apiKey, Instance: "live", Collection: coll, Dim: 8})
	qc := store.qdrantClient()
	t.Cleanup(func() {
		if qc != nil {
			_ = qc.DeleteCollection(context.Background(), coll)
		}
	})

	// Registry in a temp SQLite file.
	reg, err := OpenPageRegistry(fmt.Sprintf("%s/mmu-live-%d.db", os.TempDir(), time.Now().UnixNano()))
	if err != nil {
		t.Skipf("registry unavailable: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	// Fault journal against the real tracker; page seeded, evicted,
	// re-requested.
	journal := NewFaultJournal(client.New(vURL, vToken, 0), "")
	projectID, err := journal.EnsureProject(ctx)
	if err != nil {
		t.Skipf("vikunja unavailable: %v", err)
	}

	vec := make([]float32, 8)
	if err := store.UpsertPages(ctx, [][]float32{vec}, Page{Key: "task-1666", TaskID: 1666, SessionID: "ses-live", Tier: TierCold, Source: SourceTask}); err != nil {
		t.Skipf("qdrant unavailable: %v", err)
	}
	h := NewFaultHandler(NewFaultDetector(reg), NewTierOps(store), journal, nil)
	if _, fault, err := h.OnAccess(ctx, "ses-live", "task-1666", "task_get", 1666); err != nil || fault {
		t.Fatalf("first access must not fault: %v (%v)", fault, err)
	}
	if err := reg.MarkPageState(ctx, "ses-live", "task-1666", StateEvicted); err != nil {
		t.Fatal(err)
	}
	ev, fault, err := h.OnAccess(ctx, "ses-live", "task-1666", "task_get", 1666)
	if err != nil || !fault {
		t.Fatalf("re-request must fault: %v (%v)", fault, err)
	}

	// Page pinned in Qdrant.
	pages, err := store.GetPages(ctx, Filter{Tier: TierPinned}, 0)
	if err != nil || len(pages) != 1 || pages[0].Key != "task-1666" {
		t.Fatalf("auto-pin: %d pages (%v)", len(pages), err)
	}

	// Fault task exists in the journal project with the fault label.
	var tasks []map[string]any
	if err := client.New(vURL, vToken, 0).ProjectTasks(ctx, int(projectID), client.ListParams{Filter: "done = false"}, &tasks); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, task := range tasks {
		if str(task["title"]) == FaultTaskTitle(ev) {
			found = true
			// Cleanup the probe task; the project/label stay (the
			// journal is the deliverable).
			_ = client.New(vURL, vToken, 0).DeleteTask(ctx, int(asInt64(task["id"])))
			break
		}
	}
	if !found {
		t.Fatalf("fault task %q not found in project %d: %d open tasks", FaultTaskTitle(ev), projectID, len(tasks))
	}
	t.Logf("e2e ok: fault %s journaled, page pinned, project %q id=%d", ev.PageKey, journal.projectTitle, projectID)
}

// TestLiveE2EWorkingSetView is the MMU-3.2 acceptance run: the vitrine
// task in Vikunja must match the SQLite store after mutations. Gated:
//
//	VIKUNJA_URL=… VIKUNJA_TOKEN=… go test ./internal/mmu -run TestLiveE2EWorkingSetView -v
func TestLiveE2EWorkingSetView(t *testing.T) {
	vURL, vToken := os.Getenv("VIKUNJA_URL"), os.Getenv("VIKUNJA_TOKEN")
	if vURL == "" || vToken == "" {
		t.Skip("live e2e: set VIKUNJA_URL and VIKUNJA_TOKEN")
	}
	ctx := context.Background()
	api := client.New(vURL, vToken, 0)

	reg, err := OpenPageRegistry(fmt.Sprintf("%s/mmu-view-%d.db", os.TempDir(), time.Now().UnixNano()))
	if err != nil {
		t.Skipf("registry unavailable: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	view := NewWorkingSetView(api, "")
	if _, err := view.ensureTask(ctx, "ses-view-probe"); err != nil {
		t.Skipf("vikunja unavailable: %v", err)
	}
	projectID, err := ensureProject(ctx, api, DefaultWorkingSetProjectTitle)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate the store, sync, then read the tracker back and compare —
	// the AC is a store↔tracker diff.
	_ = reg.AddToWorkingSet(ctx, "ses-view-probe", "task-1668", ReasonFault)
	_ = reg.AddToWorkingSet(ctx, "ses-view-probe", "task-1667", ReasonManual)
	if err := syncView(ctx, view, reg, "ses-view-probe"); err != nil {
		t.Skipf("vikunja unavailable: %v", err)
	}
	entries, err := reg.WorkingSet(ctx, "ses-view-probe")
	if err != nil {
		t.Fatal(err)
	}
	var tasks []map[string]any
	if err := api.ProjectTasks(ctx, int(projectID), client.ListParams{Filter: "done = false"}, &tasks); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, task := range tasks {
		if str(task["title"]) != ViewTaskTitle("ses-view-probe") {
			continue
		}
		desc := str(task["description"])
		want := viewBlock(entries)
		if !strings.Contains(desc, want) {
			t.Fatalf("tracker vitrine diverged from store:\nwant block:\n%s\ngot:\n%s", want, desc)
		}
		found = true
		// Probe cleanup: the task is bookkeeping, remove it; project/label stay.
		_ = api.DeleteTask(ctx, int(asInt64(task["id"])))
	}
	if !found {
		t.Fatalf("vitrine task %q not found in project %d", ViewTaskTitle("ses-view-probe"), projectID)
	}
	t.Logf("e2e ok: working set view matches store (%d pages), project id=%d", len(entries), projectID)
}
