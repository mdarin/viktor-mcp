package mmu

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"viktor/internal/client"
)

// DefaultGraphKinds is the relation kinds the dependency graph follows.
// It is the "structure of intent" signal: what the active task breaks
// down into (subtask), what it blocks and what blocks it. Mirror and
// bookkeeping kinds (parenttask pulls the whole tree upward) are
// deliberately out of the default.
var DefaultGraphKinds = []string{"subtask", "blocking", "blocked", "related"}

// DepNode is one vertex of the active task's dependency graph.
type DepNode struct {
	TaskID   int64  `json:"task_id"`
	Title    string `json:"title"`
	Done     bool   `json:"done"`
	Relation string `json:"relation"`      // kind linking this node to its parent
	ParentID int64  `json:"parent_id"`     // 0 for the root
	Depth    int    `json:"depth"`         // 0 = the active task itself
	Why      string `json:"why"`           // why-trace, internal/scoring style
}

// DepGraph is the local dependency graph of the active task (card
// MMU-4.1): the "structure of intent" signal attention/frequency
// scoring cannot see.
type DepGraph struct {
	Root  int64     `json:"root"`
	Depth int       `json:"depth"`
	Nodes []DepNode `json:"nodes"`
}

// GraphBuilder walks task relations 1–2 steps deep from the active
// task. Traversal is deterministic (kinds and tasks sorted) and
// cycle-proof (visited set) — a relation cycle can never hang it.
type GraphBuilder struct {
	api   *client.Client
	depth int
	kinds []string
}

// NewGraphBuilder wires the builder; depth ≤ 0 or > 2 clamps to the
// card's 1–2-steps window, empty kinds fall back to DefaultGraphKinds.
func NewGraphBuilder(api *client.Client, depth int, kinds []string) *GraphBuilder {
	if depth <= 0 || depth > 2 {
		depth = 2
	}
	if len(kinds) == 0 {
		kinds = DefaultGraphKinds
	}
	follow := make(map[string]struct{}, len(kinds))
	for _, k := range kinds {
		follow[k] = struct{}{}
	}
	return &GraphBuilder{api: api, depth: depth, kinds: kinds}
}

// relatedTask is one entry of the tracker's related_tasks payload.
type relatedTask struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	Done  bool   `json:"done"`
}

// Build walks the graph breadth-first from the active task. Nodes are
// returned in deterministic order (depth, then id); a task reachable
// by several paths enters once — via its first deterministic path —
// and its Why names the whole chain.
func (g *GraphBuilder) Build(ctx context.Context, taskID int64) (*DepGraph, error) {
	if g == nil || g.api == nil {
		return nil, fmt.Errorf("mmu: graph builder has no api")
	}
	if taskID <= 0 {
		return nil, fmt.Errorf("mmu: graph needs a task id, got %d", taskID)
	}
	graph := &DepGraph{Root: taskID, Depth: g.depth}
	seen := map[int64]struct{}{taskID: {}}

	type frontier struct {
		id       int64
		title    string
		done     bool
		relation string
		parent   int64
		depth    int
		why      string
	}
	level := []frontier{{
		id: taskID, why: fmt.Sprintf("active task %d", taskID),
	}}
	for d := 0; d < g.depth; d++ {
		// Deterministic expansion order: current level is already in
		// id order from the previous round's sort.
		var next []frontier
		for _, f := range level {
			rels, err := g.fetchRelated(ctx, f.id)
			if err != nil {
				return nil, err
			}
			for _, kind := range g.kinds {
				tasks, ok := rels[kind]
				if !ok {
					continue
				}
				sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
				for _, t := range tasks {
					if t.ID == 0 {
						continue
					}
					if _, ok := seen[t.ID]; ok {
						// Cycle or diamond: the task is already in the
						// graph — never re-visit, never hang.
						continue
					}
					seen[t.ID] = struct{}{}
					why := fmt.Sprintf("%s %d «%s» of %d", kind, t.ID, t.Title, f.id)
					if f.parent != 0 {
						why = fmt.Sprintf("%s (%s)", why, f.why)
					}
					next = append(next, frontier{
						id: t.ID, title: t.Title, done: t.Done,
						relation: kind, parent: f.id, depth: d + 1, why: why,
					})
					graph.Nodes = append(graph.Nodes, DepNode{
						TaskID: t.ID, Title: t.Title, Done: t.Done,
						Relation: kind, ParentID: f.id, Depth: d + 1, Why: why,
					})
				}
			}
		}
		if len(next) == 0 {
			break
		}
		sort.Slice(next, func(i, j int) bool { return next[i].id < next[j].id })
		level = next
	}
	// Root first, then depth/id order.
	sort.SliceStable(graph.Nodes, func(i, j int) bool {
		if graph.Nodes[i].Depth != graph.Nodes[j].Depth {
			return graph.Nodes[i].Depth < graph.Nodes[j].Depth
		}
		return graph.Nodes[i].TaskID < graph.Nodes[j].TaskID
	})
	return graph, nil
}

// Keys returns the page keys the graph implies (task-<id> per node),
// in graph order — the prefetch queue of card MMU-4.2.
func (g *DepGraph) Keys() []string {
	keys := make([]string, 0, len(g.Nodes)+1)
	keys = append(keys, fmt.Sprintf("task-%d", g.Root))
	for _, n := range g.Nodes {
		keys = append(keys, fmt.Sprintf("task-%d", n.TaskID))
	}
	return keys
}

// fetchRelated reads the task's related_tasks map, filtering to the
// configured kinds.
func (g *GraphBuilder) fetchRelated(ctx context.Context, taskID int64) (map[string][]relatedTask, error) {
	var task map[string]any
	if err := g.api.Get(ctx, fmt.Sprintf("/tasks/%d?related=true", taskID), nil, &task); err != nil {
		return nil, fmt.Errorf("mmu: graph fetch task %d: %w", taskID, err)
	}
	out := map[string][]relatedTask{}
	raw, ok := task["related_tasks"].(map[string]any)
	if !ok {
		return out, nil
	}
	for _, kind := range g.kinds {
		list, ok := raw[kind].([]any)
		if !ok {
			continue
		}
		for _, it := range list {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			out[kind] = append(out[kind], relatedTask{
				ID:    asInt64(m["id"]),
				Title: str(m["title"]),
				Done:  truthy(m["done"]),
			})
		}
	}
	return out, nil
}

func truthy(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

// String renders the graph for logs and vitrines.
func (g *DepGraph) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "dep graph of task %d (depth %d):", g.Root, g.Depth)
	for _, n := range g.Nodes {
		fmt.Fprintf(&b, "\n  %s", n.Why)
	}
	return b.String()
}
