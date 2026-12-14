package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"viktor/internal/memory"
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

		return nil, map[string]any{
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
		}, nil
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
