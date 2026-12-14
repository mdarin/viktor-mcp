package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"viktor/internal/client"
	"viktor/internal/fsmstate"
	"viktor/internal/memory"
	"viktor/internal/mmu"
	"viktor/internal/trajectory"
	"viktor/internal/verifier"
)

// TrajectoryCheckIn is the input of trajectory_check (ADR 0006, card
// #1695): the epic-level drift operator diff(observed, target).
type TrajectoryCheckIn struct {
	TaskID   int    `json:"task_id" jsonschema:"epic task id (claimed via claim_task, which recorded the baseline)"`
	Repo     string `json:"repo,omitempty" jsonschema:"path to the git repo (default: working directory)"`
	Instance string `json:"instance,omitempty"`
}

// handleTrajectoryCheck runs the advisory drift operator: target = the
// epic's anchors (live from the tracker — an updated description is a
// revised target, ADR 0006 §4), observed = the cumulative diff
// baseline..HEAD recorded at claim time. It never blocks: every failure
// degrades to {supported:false}, and the verdict is data, not a gate.
func handleTrajectoryCheck(r *Registry) mcp.ToolHandlerFor[TrajectoryCheckIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in TrajectoryCheckIn) (*mcp.CallToolResult, any, error) {
		unsupported := func(reason string) (*mcp.CallToolResult, any, error) {
			return nil, map[string]any{"supported": false, "task_id": in.TaskID, "reason": reason, "advisory": true}, nil
		}
		s, inst, err := r.fsmFor(in.Instance)
		if err != nil {
			return unsupported(fmt.Sprintf("fsm store: %v", err))
		}
		tr, ok, err := s.GetTrajectory(ctx, inst, in.TaskID)
		if err != nil {
			return unsupported(fmt.Sprintf("trajectory state: %v", err))
		}
		if !ok {
			return unsupported("no trajectory recorded: claim the epic via claim_task first (baseline+anchors are recorded for epics)")
		}
		if tr.BaselineSHA == "" {
			return unsupported("baseline unavailable: git HEAD did not resolve at claim time; re-claim with a repo path")
		}
		repo := in.Repo
		if repo == "" {
			if tr.Repo != "" {
				repo = tr.Repo
			} else {
				repo, _ = os.Getwd()
			}
		}
		head, err := gitHead(ctx, repo)
		if err != nil {
			return unsupported(fmt.Sprintf("git artifact check: %v", err))
		}
		diff, err := gitDiffRange(ctx, repo, tr.BaselineSHA, head)
		if err != nil {
			return unsupported(fmt.Sprintf("cumulative diff: %v", err))
		}

		v, err := r.advisoryVerifierFor(in.Instance)
		if err != nil {
			return unsupported(fmt.Sprintf("verifier config: %v", err))
		}
		verdict, err := v.Verify(ctx, in.TaskID, diff)
		if err != nil {
			// Embedder/index unavailable → degradation, never an error
			// (the operator must not break the tool path).
			return unsupported(fmt.Sprintf("semantic backend: %v", err))
		}

		// Coverage over the epic's current anchors (re-fetched by Verify;
		// recompute locally for the per-anchor breakdown).
		api, err := r.clientFor(in.Instance)
		if err != nil {
			return unsupported(fmt.Sprintf("tracker client: %v", err))
		}
		var task map[string]any
		if err := api.GetTask(ctx, in.TaskID, &task); err != nil {
			return unsupported(fmt.Sprintf("fetch task: %v", err))
		}
		title, _ := task["title"].(string)
		desc, _ := task["description"].(string)
		covered, missed := verifier.AnchorCoverage(verifier.Anchors(title, desc), diff)

		out := map[string]any{
			"supported":    true,
			"advisory":     true,
			"task_id":      in.TaskID,
			"baseline_sha": tr.BaselineSHA,
			"head":         head,
			"drift":        verdict.Drift,
			"semantic":     verdict.Semantic,
			"exact":        verdict.Exact,
			"reason":       verdict.Reason,
			"coverage": map[string]any{
				"total":   len(covered) + len(missed),
				"covered": covered,
				"missed":  missed,
			},
		}
		// Drift journal (card #1697): a drift event accumulates in the
		// dedicated project, deduped by (task, missed-anchor set).
		// Best-effort: a broken tracker never breaks the check.
		if verdict.Drift {
			if occ, ok := r.recordDrift(ctx, inst, trajectory.DriftEvent{
				Kind: "epic", TaskID: in.TaskID, EpicID: in.TaskID,
				Semantic: verdict.Semantic, Exact: verdict.Exact,
				Missed: missed, Reason: verdict.Reason,
			}); ok {
				out["drift_recorded"] = map[string]any{"occurrences": occ}
			}
			// MMU closure (card #1699): next to the drift signal — the
			// trajectory tasks that continue it (graph prefetch).
			out["trajectory_hints"] = r.trajectoryHints(ctx, api, in.TaskID)
		}
		return nil, out, nil
	}
}

// advisoryVerifierFor builds the verifier for the trajectory operator:
// identical backends to verify_review, but no shadow store — a drift
// verdict here is data for the agent, never a Shadow Task (ADR 0006 §1).
func (r *Registry) advisoryVerifierFor(instance string) (*verifier.Verifier, error) {
	cfg, ok := r.memoryFor(instance)
	if !ok {
		return nil, fmt.Errorf("no memory section for instance %q; add a \"memory\" section to the config (ADR 0003)", orDefault(instance, r.active))
	}
	api, err := r.clientFor(instance)
	if err != nil {
		return nil, err
	}
	vcfg := verifier.Config{
		Instance:     orDefault(instance, r.active),
		QdrantURL:    cfg.QdrantURL,
		OllamaURL:    cfg.OllamaURL,
		EmbedModel:   cfg.EmbedModel,
		Collection:   cfg.Collection,
		QdrantAPIKey: cfg.QdrantAPIKey,
	}.WithDefaults()
	return verifier.New(vcfg, api, memory.NewOllama(vcfg.OllamaURL), memory.NewQdrant(vcfg.QdrantURL, vcfg.QdrantAPIKey), verifier.GitDiff, nil), nil
}

// gitDiffRange returns the cumulative diff of a commit range
// (baseline...head, merge-base semantics) for a repo.
func gitDiffRange(ctx context.Context, repo, baseline, head string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "diff", baseline+"..."+head).Output() // #nosec G204 -- repo and revspecs come from the caller's config and the recorded baseline
	if err != nil {
		return "", fmt.Errorf("git -C %s diff %s...%s: %w", repo, baseline, head, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// journalFor returns (and lazily builds) the drift journal of an
// instance (card #1697). Errors surface when the tracker is
// unreachable; callers treat them as no-op (деградация).
func (r *Registry) journalFor(instance string) (*trajectory.Journal, error) {
	api, err := r.clientFor(instance)
	if err != nil {
		return nil, err
	}
	r.trajMu.Lock()
	defer r.trajMu.Unlock()
	if r.trajJournals == nil {
		r.trajJournals = map[string]*trajectory.Journal{}
	}
	if j, ok := r.trajJournals[instance]; ok {
		return j, nil
	}
	j := trajectory.NewJournal(api, "")
	r.trajJournals[instance] = j
	return j, nil
}

// recordDrift journals a drift event best-effort: an unreachable
// tracker or a failed write is a no-op — advisory data must never
// break the operator path (ADR 0006 §1). Returns (occurrences, ok).
// The event is also a session page in the MMU (card #1699) and feeds
// the drift counters surfaced by mmu_status.
func (r *Registry) recordDrift(ctx context.Context, instance string, e trajectory.DriftEvent) (int, bool) {
	j, err := r.journalFor(instance)
	if err != nil {
		return 0, false
	}
	id, occ, err := j.RecordDrift(ctx, e)
	if err != nil {
		return 0, false
	}
	// Epic-card summary on the first occurrence only (no card spam).
	_ = j.EpicSummary(ctx, e, occ)
	_ = id
	r.trajDrifts.Add(1)
	if occ > 1 {
		r.trajDeduped.Add(1)
	}
	r.observeTrajectoryPage(ctx, SessionIDFromContext(ctx),
		mmu.DriftPageKey(e.Kind, int64(e.TaskID)), "trajectory", false)
	return occ, true
}

// trajectoryHints walks the epic's dependency graph (subtask/blocking/
// blocked edges, 1 step) and renders the trajectory tasks around a
// drift signal — the prefetch half of the MMU closure (card #1699):
// the agent holding the signal sees which tasks continue the
// trajectory. Errors degrade to no hints.
func (r *Registry) trajectoryHints(ctx context.Context, api *client.Client, epicID int) []map[string]any {
	g, err := mmu.NewGraphBuilder(api, 1, nil).Build(ctx, int64(epicID))
	if err != nil {
		return nil
	}
	out := []map[string]any{}
	for _, n := range g.Nodes {
		out = append(out, map[string]any{
			"task_id": n.TaskID, "title": n.Title,
			"relation": n.Relation, "done": n.Done, "why": n.Why,
		})
	}
	if len(out) > 0 {
		r.trajHinted.Add(1)
	}
	return out
}

// stepVerdict is the per-step half of the trajectory operator
// diff(observed-step, desired-step) (ADR 0006, card #1696): when a done
// task belongs to an epic with a recorded trajectory, the step diff
// (previous step SHA or the epic baseline ... HEAD) is verified against
// the subtask's own anchors (title + DoD lines). The verdict is advisory
// data attached to the done result; any failure returns nil — the
// transition must never break. The step is recorded (trajectory
// history) even when the semantic backend is unavailable: the position
// on the trajectory is a fact, the verdict is an opinion.
func (r *Registry) stepVerdict(ctx context.Context, s *fsmstate.Store, inst string, taskID int, repo string) (map[string]any, error) {
	api, err := r.clientFor(inst)
	if err != nil {
		return nil, err
	}
	epicID, err := epicOf(ctx, api, taskID)
	if err != nil || epicID == 0 {
		return nil, err
	}
	tr, ok, err := s.GetTrajectory(ctx, inst, epicID)
	if err != nil || !ok || tr.BaselineSHA == "" {
		return nil, err
	}
	if repo == "" {
		if tr.Repo != "" {
			repo = tr.Repo
		} else {
			repo, _ = os.Getwd()
		}
	}
	head, err := gitHead(ctx, repo)
	if err != nil {
		return nil, err
	}
	prev, ok, err := s.LastStep(ctx, inst, epicID)
	if err != nil {
		return nil, err
	}
	from := tr.BaselineSHA
	if ok {
		from = prev.SHA
	}
	// Record the step first: the position is a fact.
	if _, err := s.RecordStep(ctx, inst, epicID, taskID, head); err != nil {
		return nil, err
	}
	if from == head {
		return map[string]any{
			"advisory": true, "epic_task_id": epicID, "task_id": taskID,
			"from_sha": from, "head": head,
			"reason": "no commits since the previous step: nothing to verify",
		}, nil
	}
	diff, err := gitDiffRange(ctx, repo, from, head)
	if err != nil {
		return nil, err
	}
	v, err := r.advisoryVerifierFor(inst)
	if err != nil {
		return nil, err
	}
	verdict, err := v.Verify(ctx, taskID, diff)
	if err != nil {
		// Semantic backend unavailable → position recorded, verdict
		// degrades (never an error, never a gate).
		return map[string]any{
			"advisory": true, "epic_task_id": epicID, "task_id": taskID,
			"from_sha": from, "head": head,
			"reason": fmt.Sprintf("semantic backend unavailable: %v", err),
		}, nil
	}
	out := map[string]any{
		"advisory": true, "epic_task_id": epicID, "task_id": taskID,
		"from_sha": from, "head": head,
		"drift": verdict.Drift, "semantic": verdict.Semantic,
		"exact": verdict.Exact, "reason": verdict.Reason,
	}
	if verdict.Drift {
		// Drift journal (card #1697): step drifts accumulate next to
		// epic drifts, deduped per (task, missed-anchor set).
		var cur map[string]any
		missed := []string{}
		if err := api.GetTask(ctx, taskID, &cur); err == nil {
			t, _ := cur["title"].(string)
			d, _ := cur["description"].(string)
			_, missed = verifier.AnchorCoverage(verifier.Anchors(t, d), diff)
		}
		if occ, ok := r.recordDrift(ctx, inst, trajectory.DriftEvent{
			Kind: "step", TaskID: taskID, EpicID: epicID,
			Semantic: verdict.Semantic, Exact: verdict.Exact,
			Missed: missed, Reason: verdict.Reason,
		}); ok {
			out["drift_recorded"] = map[string]any{"occurrences": occ}
		}
		// MMU closure (card #1699): the drift signal arrives with the
		// trajectory context — which tasks continue the epic.
		out["trajectory_hints"] = r.trajectoryHints(ctx, api, epicID)
	}
	return out, nil
}

// epicOf returns the epic of a subtask: the first parenttask relation
// (mirror of the epic's subtask edge). 0 when the task has no epic.
func epicOf(ctx context.Context, api *client.Client, taskID int) (int, error) {
	var task map[string]any
	if err := api.Get(ctx, fmt.Sprintf("/tasks/%d?related=true", taskID), nil, &task); err != nil {
		return 0, fmt.Errorf("fsm: trajectory fetch task %d: %w", taskID, err)
	}
	raw, ok := task["related_tasks"].(map[string]any)
	if !ok {
		return 0, nil
	}
	list, ok := raw["parenttask"].([]any)
	if !ok || len(list) == 0 {
		return 0, nil
	}
	m, ok := list[0].(map[string]any)
	if !ok {
		return 0, nil
	}
	switch id := m["id"].(type) {
	case float64:
		return int(id), nil
	case int:
		return id, nil
	}
	return 0, nil
}
