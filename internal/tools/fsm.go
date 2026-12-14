package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"viktor/internal/client"
	"viktor/internal/fsmstate"
	"viktor/internal/mmu"
	"viktor/internal/platform"
	"viktor/internal/verifier"
)

// gitHead resolves HEAD of the repo backing a submit_for_review; an empty
// repo or a missing repo fails the git-artifact check.
func gitHead(ctx context.Context, repo string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "HEAD") // #nosec G204 -- repo comes from the caller's config
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git -C %s rev-parse HEAD: %w", repo, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// DefaultFSMPath returns the SQLite path of the FSM store for an instance
// (platform state dir, see internal/platform; ADR 0004).
func DefaultFSMPath(instance string) string {
	if instance == "" {
		instance = "default"
	}
	base, err := platform.StateDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "viktor-fsm", instance+".db")
	}
	return filepath.Join(base, "fsm", instance+".db")
}

var (
	fsmMu    sync.Mutex
	fsmOpens = map[string]*fsmstate.Store{}
)

// fsmFor returns (and lazily opens) the FSM store of an instance.
func (r *Registry) fsmFor(instance string) (*fsmstate.Store, string, error) {
	if instance == "" {
		instance = r.active
	}
	fsmMu.Lock()
	defer fsmMu.Unlock()
	if s, ok := fsmOpens[instance]; ok {
		return s, instance, nil
	}
	path := DefaultFSMPath(instance)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, instance, fmt.Errorf("fsm: create dir: %w", err)
	}
	s, err := fsmstate.Open(path)
	if err != nil {
		return nil, instance, err
	}
	fsmOpens[instance] = s
	return s, instance, nil
}

// CloseFSMStores closes all open FSM stores (used on shutdown/tests).
func CloseFSMStores() {
	fsmMu.Lock()
	defer fsmMu.Unlock()
	for k, s := range fsmOpens {
		_ = s.Close()
		delete(fsmOpens, k)
	}
}

type ClaimTaskIn struct {
	TaskID    int    `json:"task_id" jsonschema:"task to claim for in_progress work"`
	RequestID string `json:"request_id" jsonschema:"unique request id: a repeat with the same id returns the stored result instead of claiming twice"`
	Actor     string `json:"actor,omitempty" jsonschema:"who claims (bot user name)"`
	Repo      string `json:"repo,omitempty" jsonschema:"path to the git repo of the epic work; the baseline HEAD is captured at claim time (default: working directory)"`
	Instance  string `json:"instance,omitempty"`
}

type FSMTaskOut struct {
	TaskID    int      `json:"task_id"`
	State     string   `json:"state"`
	RequestID string   `json:"request_id,omitempty"`
	Actor     string   `json:"actor,omitempty"`
	Replayed  bool     `json:"replayed"`
	Allowed   []string `json:"allowed_next"`
}

func handleClaimTask(r *Registry) mcp.ToolHandlerFor[ClaimTaskIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in ClaimTaskIn) (*mcp.CallToolResult, any, error) {
		if in.RequestID == "" {
			return nil, nil, fmt.Errorf("request_id is required for claim_task (idempotency contract)")
		}
		s, inst, err := r.fsmFor(in.Instance)
		if err != nil {
			return nil, nil, err
		}
		var current map[string]any
		api, err := r.clientFor(in.Instance)
		if err != nil {
			return nil, nil, err
		}
		if err := api.GetTask(ctx, in.TaskID, &current); err != nil {
			return nil, nil, err
		}
		if done, _ := current["done"].(bool); done {
			return nil, map[string]any{
				"task_id": in.TaskID, "state": string(fsmstate.StateDone),
				"replayed": false, "allowed_next": fsmStrings(fsmstate.AllowedFrom(fsmstate.StateDone)),
			}, nil
		}
		claim, replayed, err := s.Claim(ctx, inst, in.TaskID, in.RequestID, in.Actor)
		if err != nil {
			return nil, nil, err
		}
		// Trajectory (ADR 0006, card #1694): epics get a baseline SHA +
		// target anchors recorded at claim time. Best-effort and
		// advisory: non-epic tasks record nothing; failures degrade to
		// a missing/empty-baseline record, never an error.
		if !replayed {
			_ = r.recordTrajectory(ctx, api, s, inst, in.TaskID, in.Repo)
		}
		out := fsmOut(claim, replayed, claim.State)
		if tr, ok, err := s.GetTrajectory(ctx, inst, in.TaskID); err == nil && ok {
			out["trajectory"] = trajectoryOut(tr)
		}
		return nil, out, nil
	}
}

// recordTrajectory detects an epic (a task with subtask relations) and
// persists its trajectory: baseline HEAD of the repo plus a target
// anchors snapshot (verifier.Anchors on title + description). It is the
// claim-time half of the trajectory operator (ADR 0006). The task is
// re-fetched with ?related=true: only that payload embeds related_tasks.
func (r *Registry) recordTrajectory(ctx context.Context, api *client.Client, s *fsmstate.Store, inst string, taskID int, repo string) error {
	var task map[string]any
	if err := api.Get(ctx, fmt.Sprintf("/tasks/%d?related=true", taskID), nil, &task); err != nil {
		return fmt.Errorf("fsm: trajectory fetch task %d: %w", taskID, err)
	}
	if !isEpic(task) {
		return nil
	}
	if repo == "" {
		repo, _ = os.Getwd()
	}
	baseline, _ := gitHead(ctx, repo)
	title, _ := task["title"].(string)
	desc, _ := task["description"].(string)
	if _, err := s.SetTrajectory(ctx, inst, taskID, baseline, repo, verifier.Anchors(title, desc)); err != nil {
		return err
	}
	// MMU closure (card #1699): the epic's target page is pinned in the
	// claiming session — the trajectory destination stays resident.
	r.observeTrajectoryPage(ctx, SessionIDFromContext(ctx),
		mmu.EpicTargetKey(int64(taskID)), "claim_task", true)
	return nil
}

// isEpic reports whether the task acts as an epic: it has tasks broken
// down into it (subtask relations). A plain task map without the
// related_tasks payload is treated as non-epic.
func isEpic(task map[string]any) bool {
	raw, ok := task["related_tasks"].(map[string]any)
	if !ok {
		return false
	}
	list, ok := raw["subtask"].([]any)
	return ok && len(list) > 0
}

// trajectoryOut renders a recorded trajectory for a claim result.
func trajectoryOut(tr fsmstate.Trajectory) map[string]any {
	return map[string]any{
		"baseline_sha": tr.BaselineSHA,
		"anchors":      tr.Anchors,
	}
}

type SubmitForReviewIn struct {
	TaskID    int    `json:"task_id"`
	RequestID string `json:"request_id,omitempty" jsonschema:"unique request id for idempotent submit"`
	Actor     string `json:"actor,omitempty"`
	Repo      string `json:"repo,omitempty" jsonschema:"path to the git repo with the work artifacts; validated before the transition"`
	Note      string `json:"note,omitempty"`
	Instance  string `json:"instance,omitempty"`
}

func handleSubmitForReview(r *Registry) mcp.ToolHandlerFor[SubmitForReviewIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in SubmitForReviewIn) (*mcp.CallToolResult, any, error) {
		s, inst, err := r.fsmFor(in.Instance)
		if err != nil {
			return nil, nil, err
		}
		if raw, ok, err := idempotentResult(ctx, s, inst, in.RequestID); err != nil || ok {
			if ok {
				return nil, decodeFSMResult(raw), nil
			}
		}
		// Git artifact check: the repo must exist and resolve HEAD.
		repo := in.Repo
		if repo == "" {
			repo, _ = os.Getwd()
		}
		head, err := gitHead(ctx, repo)
		if err != nil {
			return nil, nil, fmt.Errorf("submit_for_review: git artifact check failed: %w", err)
		}
		detail := in.Note
		if detail != "" {
			detail += " "
		}
		detail += "head=" + head
		claim, err := s.Transition(ctx, inst, in.TaskID, fsmstate.StateInReview, in.RequestID, in.Actor, detail)
		if err != nil {
			return nil, nil, err
		}
		out := fsmOut(claim, false, claim.State)
		out["head"] = head
		if err := s.StoreIdempotent(ctx, inst, in.RequestID, "submit_for_review", out); err != nil {
			return nil, nil, err
		}
		// Semantic Verifier (card #57): the diff is checked in the
		// background; a drift queues a Shadow Task correction. The
		// review response never waits for it.
		r.verifyAsync(inst, in.TaskID, repo)
		return nil, out, nil
	}
}

type FSMStateIn struct {
	TaskID    int    `json:"task_id"`
	To        string `json:"to,omitempty" jsonschema:"target state; empty = report current state only"`
	RequestID string `json:"request_id,omitempty"`
	Actor     string `json:"actor,omitempty"`
	Repo      string `json:"repo,omitempty" jsonschema:"path to the git repo; on done of an epic subtask the per-step trajectory verdict is computed against it (default: working directory)"`
	Instance  string `json:"instance,omitempty"`
}

func handleFSMState(r *Registry) mcp.ToolHandlerFor[FSMStateIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in FSMStateIn) (*mcp.CallToolResult, any, error) {
		s, inst, err := r.fsmFor(in.Instance)
		if err != nil {
			return nil, nil, err
		}
		if in.To == "" {
			claim, tracked, err := s.GetClaim(ctx, inst, in.TaskID)
			if err != nil {
				return nil, nil, err
			}
			from := fsmstate.StateBacklog
			if tracked {
				from = claim.State
			}
			return nil, map[string]any{
				"task_id": in.TaskID, "tracked": tracked, "state": string(from),
				"allowed_next": fsmStrings(fsmstate.AllowedFrom(from)),
			}, nil
		}
		to, err := fsmstate.ParseState(in.To)
		if err != nil {
			return nil, nil, err
		}
		if raw, ok, err := idempotentResult(ctx, s, inst, in.RequestID); err != nil || ok {
			if ok {
				return nil, decodeFSMResult(raw), nil
			}
		}
		claim, err := s.Transition(ctx, inst, in.TaskID, to, in.RequestID, in.Actor, "")
		if err != nil {
			return nil, nil, err
		}
		out := fsmOut(claim, false, claim.State)
		// Per-step trajectory verdict (ADR 0006, card #1696): on done of
		// an epic subtask the step diff is checked against the subtask's
		// own anchors. Best-effort advisory: failures drop the field,
		// never the transition.
		if to == fsmstate.StateDone {
			if sv, err := r.stepVerdict(ctx, s, inst, in.TaskID, in.Repo); err == nil && sv != nil {
				out["step_trajectory"] = sv
			}
		}
		if err := s.StoreIdempotent(ctx, inst, in.RequestID, "fsm_state", out); err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	}
}

type GetTaskContextIn struct {
	TaskID   int    `json:"task_id"`
	Instance string `json:"instance,omitempty"`
}

// statusRelevance defines the context budget: which task fields are
// relevant per FSM state (card #56: только релевантное статусу).
var statusRelevance = map[fsmstate.State][]string{
	fsmstate.StateBacklog:    {"id", "title", "description", "labels", "priority", "due_date"},
	fsmstate.StateInProgress: {"id", "title", "description", "labels", "assignees", "due_date", "related_tasks"},
	fsmstate.StateInReview:   {"id", "title", "done", "percent_done", "comments", "labels"},
	fsmstate.StateDone:       {"id", "title", "done", "done_at"},
	fsmstate.StateStalled:    {"id", "title", "updated_at", "description", "labels"},
	fsmstate.StateBlocked:    {"id", "title", "description", "labels", "related_tasks"},
}

func handleGetTaskContext(r *Registry) mcp.ToolHandlerFor[GetTaskContextIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in GetTaskContextIn) (*mcp.CallToolResult, any, error) {
		s, inst, err := r.fsmFor(in.Instance)
		if err != nil {
			return nil, nil, err
		}
		claim, tracked, err := s.GetClaim(ctx, inst, in.TaskID)
		if err != nil {
			return nil, nil, err
		}
		state := fsmstate.StateBacklog
		if tracked {
			state = claim.State
		}
		api, err := r.clientFor(in.Instance)
		if err != nil {
			return nil, nil, err
		}
		var task map[string]any
		if err := api.GetTask(ctx, in.TaskID, &task); err != nil {
			return nil, nil, err
		}
		budget := map[string]any{"task_id": in.TaskID, "state": string(state), "tracked": tracked}
		for _, field := range statusRelevance[state] {
			if v, ok := task[field]; ok && v != nil {
				budget[field] = v
			}
		}
		hist, err := s.History(ctx, inst, in.TaskID)
		if err == nil && len(hist) > 0 {
			budget["history"] = hist
		}
		return nil, budget, nil
	}
}

func fsmOut(c fsmstate.Claim, replayed bool, st fsmstate.State) map[string]any {
	return map[string]any{
		"task_id": c.TaskID, "state": string(st), "request_id": c.RequestID,
		"actor": c.Actor, "replayed": replayed,
		"allowed_next": fsmStrings(fsmstate.AllowedFrom(st)),
	}
}

func fsmStrings(states []fsmstate.State) []string {
	out := make([]string, len(states))
	for i, s := range states {
		out[i] = string(s)
	}
	return out
}

func idempotentResult(ctx context.Context, s *fsmstate.Store, inst, requestID string) (json.RawMessage, bool, error) {
	if requestID == "" {
		return nil, false, nil
	}
	return s.LookupIdempotent(ctx, inst, requestID)
}

func decodeFSMResult(raw json.RawMessage) map[string]any {
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{"replayed": true}
	}
	out["replayed"] = true
	return out
}

func registerFsm(r *Registry) {
	Add(r, "claim_task", "Atomically claim a task for in_progress work with request_id idempotency (FSM)", handleClaimTask(r))
	Add(r, "submit_for_review", "Move a claimed task to in_review after validating the git artifact", handleSubmitForReview(r))
	Add(r, "fsm_state", "Report or change the FSM state of a task; forbidden transitions are rejected", handleFSMState(r))
	Add(r, "get_task_context", "Task context budgeted by its FSM state (only status-relevant fields)", handleGetTaskContext(r))
}
