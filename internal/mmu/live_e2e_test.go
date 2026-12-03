package mmu

import (
	"context"
	"fmt"
	"os"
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
