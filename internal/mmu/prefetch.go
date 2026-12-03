package mmu

import (
	"context"
	"fmt"
)

// DefaultPrefetchLimit caps one prefetch run: a graph with many
// blocking edges must not flood the working set (card MMU-4.1's
// "лимит на объём prefetch").
const DefaultPrefetchLimit = 8

// PrefetchDecision is one prefetch action with its why-trace
// (internal/scoring style: every promotion names its reason chain).
type PrefetchDecision struct {
	PageKey string `json:"page_key"`
	TaskID  int64  `json:"task_id"`
	Why     string `json:"why"`
}

// PrefetchResult reports one prefetch run.
type PrefetchResult struct {
	// Triggered says the working-set correspondence held; when false,
	// nothing changed (the "без связей поведение не меняется" AC).
	Triggered bool `json:"triggered"`
	// Decisions are the promotions actually applied, in deterministic
	// graph order, capped by the limit.
	Decisions []PrefetchDecision `json:"decisions"`
	// AlreadyWarm counts pages of blocked tasks that were cached/pinned
	// before the run (no-op, not counted as decisions).
	AlreadyWarm int `json:"already_warm"`
	// Absent counts pages of blocked tasks missing from the index
	// (never materialized) — skipped, not reconstructed.
	Absent int `json:"absent"`
}

// Prefetcher implements the CACHEsAGE-inspired policy on task
// transitions: if the active task A blocks task B and the session's
// working set covers A's graph, B's pages are promoted to cached ahead
// of need. The matrix of state transitions is replaced by the task
// graph; the hypothesis (+13–37 pp hit rate) is to be measured in
// stage 6, not presumed.
type Prefetcher struct {
	reg   *PageRegistry
	store *Store
	tiers *TierOps
	graph *GraphBuilder
	limit int
}

// NewPrefetcher wires the policy; limit ≤ 0 falls back to
// DefaultPrefetchLimit.
func NewPrefetcher(reg *PageRegistry, store *Store, tiers *TierOps, graph *GraphBuilder, limit int) *Prefetcher {
	if limit <= 0 {
		limit = DefaultPrefetchLimit
	}
	return &Prefetcher{reg: reg, store: store, tiers: tiers, graph: graph, limit: limit}
}

// PrefetchFor runs the policy for the session's active task:
//
//  1. Build the task's dependency graph (deterministic, cycle-proof).
//  2. Correspondence check: the working set must cover at least one
//     graph page (root or expanded node) — prefetching for a task the
//     session never touched would be presumption, not policy.
//  3. For every task the active task blocks, in graph order: promote
//     its page cold → cached (never pinned — prefetch is a hint, not a
//     promise), add it to the working set with reason=prefetch.
//
// Without blocking edges or without correspondence the result is a
// no-op: behavior is unchanged.
func (p *Prefetcher) PrefetchFor(ctx context.Context, sessionID string, activeTask int64) (*PrefetchResult, error) {
	if p == nil || p.reg == nil || p.store == nil || p.tiers == nil || p.graph == nil {
		return nil, ErrNotConfigured
	}
	res := &PrefetchResult{}

	graph, err := p.graph.Build(ctx, activeTask)
	if err != nil {
		return nil, err
	}
	// Only depth-1 "blocking" nodes: tasks the active task blocks.
	var blocked []DepNode
	for _, n := range graph.Nodes {
		if n.Depth == 1 && n.Relation == "blocking" {
			blocked = append(blocked, n)
		}
	}
	if len(blocked) == 0 {
		return res, nil // no transitions to anticipate
	}

	// Correspondence: the working set must cover the active task's
	// graph before we prefetch anything for it.
	set, err := p.reg.WorkingSet(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	inSet := make(map[string]struct{}, len(set))
	for _, e := range set {
		inSet[e.PageKey] = struct{}{}
	}
	covered := ""
	for _, k := range graph.Keys() {
		if _, ok := inSet[k]; ok {
			covered = k
			break
		}
	}
	if covered == "" {
		return res, nil // working set does not correspond to the graph
	}
	res.Triggered = true

	// Prefetch in deterministic graph order, capped by the limit.
	for _, n := range blocked {
		if len(res.Decisions) >= p.limit {
			break
		}
		key := fmt.Sprintf("task-%d", n.TaskID)
		pages, err := p.store.GetPages(ctx, Filter{Keys: []string{key}}, 1)
		if err != nil {
			if err == ErrNotConfigured {
				return res, nil
			}
			return res, err
		}
		if len(pages) == 0 {
			res.Absent++
			continue
		}
		tier := pages[0].Tier
		if tier == TierCached || tier == TierPinned {
			res.AlreadyWarm++
			continue
		}
		if err := p.tiers.Promote(ctx, key, TierCached); err != nil {
			return res, err
		}
		if err := p.reg.AddToWorkingSet(ctx, sessionID, key, ReasonPrefetch); err != nil {
			return res, err
		}
		if err := p.reg.insertPrefetch(ctx, sessionID, key, n.TaskID,
			fmt.Sprintf("active task %d blocks %d «%s» (working set covers %s)", activeTask, n.TaskID, n.Title, covered)); err != nil {
			return res, err
		}
		res.Decisions = append(res.Decisions, PrefetchDecision{
			PageKey: key,
			TaskID:  n.TaskID,
			Why: fmt.Sprintf("prefetched: active task %d blocks %d «%s» and the working set covers %s (promoted %s → cached)",
				activeTask, n.TaskID, n.Title, covered, tier),
		})
	}
	return res, nil
}
