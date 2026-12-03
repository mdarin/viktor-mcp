package mmu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"viktor/internal/client"
)

// graphFake serves /tasks/<id>?related=true from a fixed adjacency
// map: taskID → kind → task ids.
type graphFake struct {
	adj map[int64]map[string][]int64
}

func graphSetup(t *testing.T, adj map[int64]map[string][]int64) (*GraphBuilder, *graphFake) {
	t.Helper()
	f := &graphFake{adj: adj}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/tasks/", func(w http.ResponseWriter, r *http.Request) {
		var id int64
		fmt.Sscanf(r.URL.Path, "/api/v2/tasks/%d", &id)
		if id == 99 { // the "task deleted from the tracker" case
			http.NotFound(w, r)
			return
		}
		rels, ok := f.adj[id]
		if !ok {
			// A task with no relations answers an empty payload.
			writeJSON(w, map[string]any{"id": float64(id), "related_tasks": map[string]any{}})
			return
		}
		related := map[string]any{}
		for kind, ids := range rels {
			list := []any{}
			for _, tid := range ids {
				list = append(list, map[string]any{
					"id":         float64(tid),
					"title":      fmt.Sprintf("task %d", tid),
					"done":       tid%2 == 0,
					"project_id": float64(8),
				})
			}
			related[kind] = list
		}
		writeJSON(w, map[string]any{"id": float64(id), "related_tasks": related})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	api := client.New(srv.URL, "t", 5*time.Second)
	return NewGraphBuilder(api, 0, nil), f
}

func TestGraphBuildsTwoLevelsDeterministically(t *testing.T) {
	g, _ := graphSetup(t, map[int64]map[string][]int64{
		1: {"subtask": {3, 2}, "blocking": {4}},
		2: {"subtask": {6, 5}},
		3: {},
	})
	ctx := context.Background()
	g1, err := g.Build(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	g2, _ := g.Build(ctx, 1)
	if fmt.Sprint(g1) != fmt.Sprint(g2) {
		t.Fatal("two builds diverged — traversal is not deterministic")
	}
	if g1.Root != 1 || g1.Depth != 2 {
		t.Fatalf("graph header: %+v", g1)
	}
	// Depth 1: 2,3,4 (id order); depth 2: only 2's children 5,6 — 3 has
	// no children and 4 is not expanded past depth 2 window... it is
	// expanded at depth 2 only if it had children (it has none).
	if len(g1.Nodes) != 5 {
		t.Fatalf("nodes: %+v", g1.Nodes)
	}
	if g1.Nodes[0].TaskID != 2 || g1.Nodes[0].Depth != 1 || g1.Nodes[0].Relation != "subtask" {
		t.Fatalf("first node: %+v", g1.Nodes[0])
	}
	if g1.Nodes[3].TaskID != 5 || g1.Nodes[3].Depth != 2 || g1.Nodes[3].ParentID != 2 {
		t.Fatalf("depth-2 node: %+v", g1.Nodes[3])
	}
	// Why-trace chains the path: «5 … of 2 (subtask 2 «task 2» of 1)».
	if !strings.Contains(g1.Nodes[3].Why, "of 2") || !strings.Contains(g1.Nodes[3].Why, "of 1") {
		t.Fatalf("why trace: %q", g1.Nodes[3].Why)
	}
	// Keys: root first, then graph order — the prefetch queue.
	keys := g1.Keys()
	want := []string{"task-1", "task-2", "task-3", "task-4", "task-5", "task-6"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("keys: %v", keys)
	}
}

func TestGraphCycleDoesNotHang(t *testing.T) {
	// 1 → 2 → 3 → 1: the cycle must terminate the walk, not hang it.
	g, _ := graphSetup(t, map[int64]map[string][]int64{
		1: {"blocking": {2}},
		2: {"blocking": {3}},
		3: {"blocking": {1}},
	})
	done := make(chan *DepGraph, 1)
	errCh := make(chan error, 1)
	go func() {
		graph, err := g.Build(context.Background(), 1)
		if err != nil {
			errCh <- err
			return
		}
		done <- graph
	}()
	select {
	case err := <-errCh:
		t.Fatal(err)
	case gRes := <-done:
		ids := map[int64]bool{}
		for _, n := range gRes.Nodes {
			if ids[n.TaskID] {
				t.Fatalf("task %d visited twice", n.TaskID)
			}
			ids[n.TaskID] = true
		}
		if len(gRes.Nodes) != 2 { // 2 and 3; 1 is already in the graph
			t.Fatalf("cycle nodes: %+v", gRes.Nodes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("graph traversal hung on a cycle")
	}
}

func TestGraphDiamondVisitedOnce(t *testing.T) {
	// 1 → 2,3; 2,3 → 4: task 4 appears once, via the first path (2).
	g, _ := graphSetup(t, map[int64]map[string][]int64{
		1: {"subtask": {2, 3}},
		2: {"subtask": {4}},
		3: {"subtask": {4}},
	})
	gRes, err := g.Build(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, n := range gRes.Nodes {
		if n.TaskID == 4 {
			count++
			if n.ParentID != 2 {
				t.Fatalf("first deterministic path must win: %+v", n)
			}
		}
	}
	if count != 1 {
		t.Fatalf("diamond node visited %d times", count)
	}
}

func TestGraphDepthClampAndUnknownTask(t *testing.T) {
	g, _ := graphSetup(t, map[int64]map[string][]int64{
		1: {"subtask": {2}},
	})
	ctx := context.Background()
	if _, err := g.Build(ctx, 0); err == nil {
		t.Fatal("task 0 must fail")
	}
	var nilB *GraphBuilder
	if _, err := nilB.Build(ctx, 1); err == nil {
		t.Fatal("nil builder must fail")
	}
	// Unknown task: tracker 404s — the error surfaces, the caller
	// degrades to no prefetch.
	gRes, err := g.Build(ctx, 1)
	if err != nil || len(gRes.Nodes) != 1 {
		t.Fatalf("known task: %+v (%v)", gRes, err)
	}
	if _, err := g.Build(ctx, 99); err == nil {
		t.Fatal("missing task must surface")
	}
}

// compile-time guards on helpers used above.
var (
	_ = json.NewDecoder
	_ = strconv.Itoa
)
