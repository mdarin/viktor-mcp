package mmu

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"

	"viktor/internal/client"
)

// Machine-managed labels: tasks carrying them are MMU bookkeeping, not
// agent work — today_* and board views exclude them (card MMU-2.3 AC).
const (
	LabelFault      = "fault"
	LabelWorkingSet = "working_set"
)

// DefaultFaultProjectTitle is the dedicated journal project; the
// working board (viktor-tracker) must stay clean of fault tasks.
const DefaultFaultProjectTitle = "viktor-mmu-faults"

// FaultJournal writes fault events into a dedicated Vikunja project:
// one task per fault with page/session/active-task context. Vikunja is
// the observation surface ("журнал"), SQLite stays the machine ledger.
type FaultJournal struct {
	api          *client.Client
	projectTitle string

	mu        sync.Mutex
	projectID int64
	labelID   int64
}

// NewFaultJournal wires a journal; empty projectTitle falls back to
// DefaultFaultProjectTitle.
func NewFaultJournal(api *client.Client, projectTitle string) *FaultJournal {
	if projectTitle == "" {
		projectTitle = DefaultFaultProjectTitle
	}
	return &FaultJournal{api: api, projectTitle: projectTitle}
}

// ensureProject find-or-creates a project by exact title.
func ensureProject(ctx context.Context, api *client.Client, title string) (int64, error) {
	id, err := projectIDByTitle(ctx, api, title)
	if err != nil {
		return 0, err
	}
	if id != 0 {
		return id, nil
	}
	var created map[string]any
	if err := api.CreateProject(ctx, map[string]any{"title": title}, &created); err != nil {
		return 0, fmt.Errorf("mmu: create project %q: %w", title, err)
	}
	id = asInt64(created["id"])
	if id == 0 {
		return 0, fmt.Errorf("mmu: project %q created without id", title)
	}
	return id, nil
}

// projectIDByTitle returns the id of the project titled title, 0 when
// absent.
func projectIDByTitle(ctx context.Context, api *client.Client, title string) (int64, error) {
	var projects []map[string]any
	if err := api.ListProjects(ctx, client.ListParams{}, &projects); err != nil {
		return 0, fmt.Errorf("mmu: list projects: %w", err)
	}
	for _, p := range projects {
		if str(p["title"]) == title {
			id := asInt64(p["id"])
			if id == 0 {
				return 0, fmt.Errorf("mmu: project %q has no id", title)
			}
			return id, nil
		}
	}
	return 0, nil
}

// EnsureProject find-or-creates the journal project and the fault
// label; the ids are cached for the process lifetime. Public so wiring
// can pre-provision (and so a broken tracker surfaces at startup, not
// on the first fault).
func (j *FaultJournal) EnsureProject(ctx context.Context) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.projectID != 0 {
		return j.projectID, nil
	}
	id, err := ensureProject(ctx, j.api, j.projectTitle)
	if err != nil {
		return 0, err
	}
	j.projectID = id

	// Label is global (account-wide) in Vikunja: find-or-create once.
	var labels []client.Label
	if err := j.api.ListLabels(ctx, client.ListParams{}, &labels); err != nil {
		return id, fmt.Errorf("mmu: journal list labels: %w", err)
	}
	for _, l := range labels {
		if l.Title == LabelFault {
			j.labelID = int64(l.ID)
			break
		}
	}
	if j.labelID == 0 {
		var created client.Label
		if err := j.api.CreateLabel(ctx, map[string]any{"title": LabelFault}, &created); err != nil {
			return id, fmt.Errorf("mmu: journal create label: %w", err)
		}
		j.labelID = int64(created.ID)
	}
	return id, nil
}

// FaultTaskTitle is the deterministic title of a fault task; tests and
// live checks match on it.
func FaultTaskTitle(e FaultEvent) string {
	return fmt.Sprintf("page fault: %s · session %s", e.PageKey, e.SessionID)
}

// RecordFault writes the fault as a Vikunja task in the journal
// project, labeled fault. Returns the task id.
func (j *FaultJournal) RecordFault(ctx context.Context, e FaultEvent) (int64, error) {
	projectID, err := j.EnsureProject(ctx)
	if err != nil {
		return 0, err
	}
	desc := fmt.Sprintf(
		"Auto-generated page fault (semantic MMU, ADR 0005).\n\n"+
			"- page: %s\n- session: %s\n- active task: %s\n- tool: %s\n- detected at: %s\n",
		e.PageKey, e.SessionID, formatActiveTask(e.ActiveTask), e.Tool, e.DetectedAt,
	)
	body := map[string]any{
		"title":       FaultTaskTitle(e),
		"description": desc,
		"labels":      []map[string]any{{"title": LabelFault}},
	}
	var created map[string]any
	if err := j.api.CreateTask(ctx, int(projectID), body, &created); err != nil {
		return 0, fmt.Errorf("mmu: journal record fault: %w", err)
	}
	return asInt64(created["id"]), nil
}

func formatActiveTask(id int64) string {
	if id == 0 {
		return "—"
	}
	return strconv.FormatInt(id, 10)
}

// asInt64 coerces the JSON numbers Vikunja returns (float64) and also
// accepts json.Number / int forms from fakes.
func asInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	default:
		return 0
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
