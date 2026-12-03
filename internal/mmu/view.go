package mmu

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"viktor/internal/client"
)

// DefaultWorkingSetProjectTitle is the dedicated vitrine project; like
// the fault journal it stays off the working board (card MMU-3.2).
const DefaultWorkingSetProjectTitle = "viktor-mmu-workingset"

// viewMarker opens/closes the machine block the view owns inside the
// task description. Everything outside the block is foreign content and
// is preserved verbatim on every sync (append/merge semantics).
const (
	viewMarkerOpen  = "<!-- viktor:mmu-workingset v1"
	viewMarkerClose = "-->"
)

// WorkingSetView mirrors a session's working set into a Vikunja task:
// one task per session in the dedicated project, labeled working_set.
// The task is the observation surface ("витрина"), never storage — the
// SQLite store stays the source of truth (card MMU-3.1).
type WorkingSetView struct {
	api          *client.Client
	projectTitle string

	mu    sync.Mutex
	cache map[string]int64 // sessionID → vitrine task id
}

// NewWorkingSetView wires the view; empty projectTitle falls back to
// DefaultWorkingSetProjectTitle.
func NewWorkingSetView(api *client.Client, projectTitle string) *WorkingSetView {
	if projectTitle == "" {
		projectTitle = DefaultWorkingSetProjectTitle
	}
	return &WorkingSetView{api: api, projectTitle: projectTitle, cache: map[string]int64{}}
}

// ViewTaskTitle is the deterministic vitrine task title per session.
func ViewTaskTitle(sessionID string) string {
	return fmt.Sprintf("working set: session %s", sessionID)
}

// ensureTask find-or-creates the session's vitrine task in the view
// project; the id is cached per process lifetime.
func (v *WorkingSetView) ensureTask(ctx context.Context, sessionID string) (int64, error) {
	projectID, err := ensureProject(ctx, v.api, v.projectTitle)
	if err != nil {
		return 0, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if id, ok := v.cache[sessionID]; ok {
		return id, nil
	}
	title := ViewTaskTitle(sessionID)
	var tasks []map[string]any
	if err := v.api.ProjectTasks(ctx, int(projectID), client.ListParams{Filter: "done = false"}, &tasks); err != nil {
		return 0, fmt.Errorf("mmu: view list tasks: %w", err)
	}
	for _, t := range tasks {
		if str(t["title"]) == title {
			id := asInt64(t["id"])
			v.cache[sessionID] = id
			return id, nil
		}
	}
	var created map[string]any
	body := map[string]any{
		"title":       title,
		"description": viewBlock(nil),
		"labels":      []map[string]any{{"title": LabelWorkingSet}},
	}
	if err := v.api.CreateTask(ctx, int(projectID), body, &created); err != nil {
		return 0, fmt.Errorf("mmu: view create task: %w", err)
	}
	id := asInt64(created["id"])
	v.cache[sessionID] = id
	return id, nil
}

// Sync rewrites the machine block of the session's vitrine task from
// the store's current working set: one row per page (key, reason,
// tier-less — tiers live in Qdrant), size on top. Foreign content
// outside the marker block survives every sync; unknown sessions with
// an empty set still get their task (the vitrine shows the empty set).
func (v *WorkingSetView) Sync(ctx context.Context, sessionID string, entries []WorkingSetEntry) error {
	if v == nil || v.api == nil {
		return fmt.Errorf("mmu: working set view has no api")
	}
	if sessionID == "" {
		return fmt.Errorf("mmu: view sync needs session_id")
	}
	taskID, err := v.ensureTask(ctx, sessionID)
	if err != nil {
		return err
	}
	var current map[string]any
	if err := v.api.GetTask(ctx, int(taskID), &current); err != nil {
		return fmt.Errorf("mmu: view read task: %w", err)
	}
	desc, _ := current["description"].(string)
	updated := replaceViewBlock(desc, viewBlock(entries))
	if updated == desc {
		return nil
	}
	var out map[string]any
	if err := v.api.UpdateTask(ctx, int(taskID), map[string]any{"description": updated}, &out); err != nil {
		return fmt.Errorf("mmu: view write task: %w", err)
	}
	return nil
}

// viewBlock renders the machine block from the store entries; rows are
// sorted by page key so equal states render identically (idempotent
// syncs produce no write).
func viewBlock(entries []WorkingSetEntry) string {
	sorted := make([]WorkingSetEntry, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].PageKey < sorted[j].PageKey })
	var b strings.Builder
	fmt.Fprintf(&b, "%s size=%d\n", viewMarkerOpen, len(sorted))
	for _, e := range sorted {
		fmt.Fprintf(&b, "- %s (%s, added %s)\n", e.PageKey, e.Reason, e.AddedAt)
	}
	b.WriteString(viewMarkerClose)
	return b.String()
}

// replaceViewBlock swaps the owned block inside desc, preserving all
// foreign content; a missing block is appended.
func replaceViewBlock(desc, block string) string {
	open := strings.Index(desc, viewMarkerOpen)
	if open < 0 {
		if desc == "" {
			return block
		}
		return strings.TrimRight(desc, "\n") + "\n\n" + block
	}
	end := strings.Index(desc[open:], viewMarkerClose)
	if end < 0 {
		// Malformed block (truncated write): rebuild from the marker.
		return desc[:open] + block
	}
	end += open + len(viewMarkerClose)
	return desc[:open] + block + desc[end:]
}
