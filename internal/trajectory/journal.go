// Package trajectory implements the epic-trajectory drift journal
// (ADR 0006, card #1697): drift events accumulate in a dedicated
// Vikunja project — the observation surface — with deterministic
// dedup: a repeating drift (same task, same uncovered anchors) updates
// the existing entry instead of spawning tasks. Vikunja stays source
// of truth; the journal never blocks anything (advisory, ADR 0006 §1).
package trajectory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"viktor/internal/client"
)

// LabelDrift marks journal bookkeeping tasks (machine-managed, like
// the MMU fault label).
const LabelDrift = "drift"

// DefaultDriftProjectTitle is the dedicated journal project; the work
// board must stay clean of drift bookkeeping.
const DefaultDriftProjectTitle = "viktor-trajectory-drifts"

// DriftEvent is one drift observation: which task drifted, against
// which epic, and which anchors stayed uncovered.
type DriftEvent struct {
	Kind     string  // "epic" (trajectory_check) or "step" (subtask done)
	TaskID   int     // the task whose diff drifted
	EpicID   int     // the epic on whose trajectory the task sits (0 = unknown)
	Semantic float64
	Exact    float64
	Missed   []string // uncovered anchor texts
	Reason   string
}

// Journal writes drift events into the dedicated Vikunja project.
type Journal struct {
	api          *client.Client
	projectTitle string

	mu        sync.Mutex
	projectID int64
	labelID   int64
}

// NewJournal wires a journal; empty projectTitle falls back to
// DefaultDriftProjectTitle.
func NewJournal(api *client.Client, projectTitle string) *Journal {
	if projectTitle == "" {
		projectTitle = DefaultDriftProjectTitle
	}
	return &Journal{api: api, projectTitle: projectTitle}
}

// DriftTaskTitle is the deterministic title of a drift entry; the dedup
// key is the title (kind + task + hash of the canonical missed-anchor
// set — the same drift updates one entry, a different drift gets its
// own).
func DriftTaskTitle(e DriftEvent) string {
	missed := append([]string(nil), e.Missed...)
	sort.Strings(missed)
	sum := sha256.Sum256([]byte(strings.Join(missed, "\n")))
	return fmt.Sprintf("trajectory drift: %s task %d · %s", e.Kind, e.TaskID, hex.EncodeToString(sum[:4]))
}

// RecordDrift writes the drift event. When an entry with the same
// deterministic title already exists, it is updated (occurrence count
// incremented, details appended as a comment) instead of duplicated.
// Returns (task id, occurrences so far).
func (j *Journal) RecordDrift(ctx context.Context, e DriftEvent) (int64, int, error) {
	projectID, labelID, err := j.ensure(ctx)
	if err != nil {
		return 0, 0, err
	}
	title := DriftTaskTitle(e)
	existing, err := j.findTask(ctx, projectID, title)
	if err != nil {
		return 0, 0, err
	}
	if existing == nil {
		id, err := j.create(ctx, projectID, labelID, e, title)
		return id, 1, err
	}
	occ, err := j.bump(ctx, existing, e)
	return occ.id, occ.count, err
}

type bumpResult struct {
	id    int64
	count int
}

func (j *Journal) create(ctx context.Context, projectID, labelID int64, e DriftEvent, title string) (int64, error) {
	body := map[string]any{
		"title":       title,
		"description": driftDescription(e, 1),
	}
	if labelID != 0 {
		body["labels"] = []map[string]any{{"id": labelID}}
	} else {
		body["labels"] = []map[string]any{{"title": LabelDrift}}
	}
	var created map[string]any
	if err := j.api.CreateTask(ctx, int(projectID), body, &created); err != nil {
		return 0, fmt.Errorf("trajectory: journal record drift: %w", err)
	}
	id := asInt64(created["id"])
	if id == 0 {
		return 0, fmt.Errorf("trajectory: drift task %q created without id", title)
	}
	return id, nil
}

// bump increments the occurrence counter of an existing drift entry and
// appends the new observation as a comment (the history stays in the
// entry, no card spam).
func (j *Journal) bump(ctx context.Context, existing map[string]any, e DriftEvent) (bumpResult, error) {
	id := asInt64(existing["id"])
	desc, _ := existing["description"].(string)
	count := occurrences(desc) + 1
	body := map[string]any{"description": driftDescription(e, count)}
	if err := j.api.UpdateTask(ctx, int(id), body, nil); err != nil {
		return bumpResult{}, fmt.Errorf("trajectory: journal bump drift %d: %w", id, err)
	}
	detail := fmt.Sprintf("occurrence %d: semantic=%.2f exact=%.2f — %s", count, e.Semantic, e.Exact, e.Reason)
	if err := j.api.AddComment(ctx, int(id), map[string]any{"comment": detail}, nil); err != nil {
		return bumpResult{id, count}, fmt.Errorf("trajectory: journal drift comment: %w", err)
	}
	return bumpResult{id, count}, nil
}

// EpicSummary posts a drift summary comment to the epic's card: how
// many drifts accumulated and which anchors stay uncovered. Posted on
// the FIRST occurrence only — repeats go to the journal entry, the
// epic card must not drown in bookkeeping.
func (j *Journal) EpicSummary(ctx context.Context, e DriftEvent, occurrences int) error {
	if e.EpicID == 0 || occurrences != 1 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "trajectory drift (advisory): %s task %d — semantic=%.2f exact=%.2f; occurrences: %d",
		e.Kind, e.TaskID, e.Semantic, e.Exact, occurrences)
	if len(e.Missed) > 0 {
		b.WriteString("; uncovered anchors:\n")
		for _, m := range e.Missed {
			fmt.Fprintf(&b, "- %s\n", m)
		}
	}
	if err := j.api.AddComment(ctx, e.EpicID, map[string]any{"comment": b.String()}, nil); err != nil {
		return fmt.Errorf("trajectory: epic summary comment: %w", err)
	}
	return nil
}

func driftDescription(e DriftEvent, count int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Auto-generated trajectory drift (advisory, ADR 0006).\n\n"+
		"- kind: %s\n- task: %d\n- epic: %d\n- semantic: %.2f\n- exact: %.2f\n- occurrences: %d\n- detected at: %s\n",
		e.Kind, e.TaskID, e.EpicID, e.Semantic, e.Exact, count, nowUTC())
	if len(e.Missed) > 0 {
		b.WriteString("- uncovered anchors:\n")
		for _, m := range e.Missed {
			fmt.Fprintf(&b, "  - %s\n", m)
		}
	}
	if e.Reason != "" {
		fmt.Fprintf(&b, "- reason: %s\n", e.Reason)
	}
	return b.String()
}

// occurrences parses "occurrences: N" from a drift entry description.
func occurrences(desc string) int {
	for _, line := range strings.Split(desc, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "- occurrences:") {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "- occurrences:")))
			if err == nil {
				return n
			}
		}
	}
	return 1
}

// findTask returns the journal task with exactly this title, nil when
// absent.
func (j *Journal) findTask(ctx context.Context, projectID int64, title string) (map[string]any, error) {
	var tasks []map[string]any
	if err := j.api.ProjectTasks(ctx, int(projectID), client.ListParams{Search: title}, &tasks); err != nil {
		return nil, fmt.Errorf("trajectory: journal search: %w", err)
	}
	for _, t := range tasks {
		if str(t["title"]) == title {
			return t, nil
		}
	}
	return nil, nil
}

// ensure find-or-creates the journal project and the drift label;
// ids are cached for the process lifetime.
func (j *Journal) ensure(ctx context.Context) (int64, int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.projectID != 0 {
		return j.projectID, j.labelID, nil
	}
	var projects []map[string]any
	if err := j.api.ListProjects(ctx, client.ListParams{}, &projects); err != nil {
		return 0, 0, fmt.Errorf("trajectory: journal list projects: %w", err)
	}
	for _, p := range projects {
		if str(p["title"]) == j.projectTitle {
			j.projectID = asInt64(p["id"])
			break
		}
	}
	if j.projectID == 0 {
		var created map[string]any
		if err := j.api.CreateProject(ctx, map[string]any{"title": j.projectTitle}, &created); err != nil {
			return 0, 0, fmt.Errorf("trajectory: create project %q: %w", j.projectTitle, err)
		}
		j.projectID = asInt64(created["id"])
		if j.projectID == 0 {
			return 0, 0, fmt.Errorf("trajectory: project %q created without id", j.projectTitle)
		}
	}
	var labels []client.Label
	if err := j.api.ListLabels(ctx, client.ListParams{}, &labels); err != nil {
		return j.projectID, 0, fmt.Errorf("trajectory: journal list labels: %w", err)
	}
	for _, l := range labels {
		if l.Title == LabelDrift {
			j.labelID = int64(l.ID)
			break
		}
	}
	if j.labelID == 0 {
		var created client.Label
		if err := j.api.CreateLabel(ctx, map[string]any{"title": LabelDrift}, &created); err != nil {
			return j.projectID, 0, fmt.Errorf("trajectory: journal create label: %w", err)
		}
		j.labelID = int64(created.ID)
	}
	return j.projectID, j.labelID, nil
}

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }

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
