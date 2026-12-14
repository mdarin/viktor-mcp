package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"viktor/internal/client"
)

func TestTrajectoryCheckNoTrajectoryDegrades(t *testing.T) {
	r := fsmTestRegistry(t, map[string]any{"id": float64(42), "title": "t", "project_id": float64(8), "done": false})
	h := handleTrajectoryCheck(r)
	_, out, err := h(context.Background(), nil, TrajectoryCheckIn{TaskID: 42})
	if err != nil {
		t.Fatalf("trajectory_check must degrade, not error: %v", err)
	}
	res := out.(map[string]any)
	if res["supported"] != false {
		t.Fatalf("unsupported task must report supported=false: %+v", res)
	}
	if res["reason"] == "" || res["advisory"] != true {
		t.Fatalf("degradation must carry a reason and advisory flag: %+v", res)
	}
}

func TestTrajectoryCheckEpicWithoutBaselineDegrades(t *testing.T) {
	// Epic with subtasks, but no git repo at claim time → empty baseline.
	epic := map[string]any{
		"id": float64(42), "title": "epic", "project_id": float64(8), "done": false,
		"related_tasks": map[string]any{
			"subtask": []any{map[string]any{"id": float64(43), "title": "sub"}},
		},
	}
	r := fsmTestRegistry(t, epic)
	claim := handleClaimTask(r)
	if _, _, err := claim(context.Background(), nil, ClaimTaskIn{TaskID: 42, RequestID: "r1", Repo: "/nonexistent-repo"}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	h := handleTrajectoryCheck(r)
	_, out, err := h(context.Background(), nil, TrajectoryCheckIn{TaskID: 42})
	if err != nil {
		t.Fatalf("trajectory_check must degrade, not error: %v", err)
	}
	res := out.(map[string]any)
	if res["supported"] != false {
		t.Fatalf("empty baseline must degrade: %+v", res)
	}
	if reason, _ := res["reason"].(string); !contains(reason, "baseline") {
		t.Fatalf("reason must mention the baseline: %+v", res)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// trajectoryTestRegistry serves per-task payloads: epic 42 (with
// subtask 43/44) and children 43/44 (with parenttask 42).
func trajectoryTestRegistry(t *testing.T) *Registry {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	CloseFSMStores()
	t.Cleanup(CloseFSMStores)
	epic := map[string]any{
		"id": float64(42), "title": "epic title", "project_id": float64(8), "done": false,
		"related_tasks": map[string]any{
			"subtask": []any{
				map[string]any{"id": float64(43), "title": "sub one"},
				map[string]any{"id": float64(44), "title": "sub two"},
			},
		},
	}
	child := func(id float64, title string) map[string]any {
		return map[string]any{
			"id": id, "title": title, "project_id": float64(8), "done": false,
			"related_tasks": map[string]any{
				"parenttask": []any{map[string]any{"id": float64(42), "title": "epic title"}},
			},
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2/tasks/") {
			var task map[string]any
			switch {
			case strings.Contains(r.URL.Path, "/api/v2/tasks/42"):
				task = epic
			case strings.Contains(r.URL.Path, "/api/v2/tasks/43"):
				task = child(43, "sub one")
			case strings.Contains(r.URL.Path, "/api/v2/tasks/44"):
				task = child(44, "sub two")
			}
			_ = json.NewEncoder(w).Encode(task)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	api := client.New(srv.URL, "test", 10*time.Second)
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	r := NewRegistry(s, api)
	r.RegisterAll()
	return r
}

func TestDoneEpicSubtaskCarriesStepVerdict(t *testing.T) {
	r := trajectoryTestRegistry(t)
	claim := handleClaimTask(r)
	submit := handleSubmitForReview(r)
	st := handleFSMState(r)

	// Epic claim records the baseline.
	if _, _, err := claim(context.Background(), nil, ClaimTaskIn{TaskID: 42, RequestID: "e1", Repo: ".."}); err != nil {
		t.Fatalf("claim epic: %v", err)
	}
	// Subtask 43: claim → submit → done.
	for _, rid := range []string{"c1", "s1", "d1"} {
		_ = rid
	}
	if _, _, err := claim(context.Background(), nil, ClaimTaskIn{TaskID: 43, RequestID: "c1"}); err != nil {
		t.Fatalf("claim sub: %v", err)
	}
	if _, _, err := submit(context.Background(), nil, SubmitForReviewIn{TaskID: 43, RequestID: "s1", Repo: ".."}); err != nil {
		t.Fatalf("submit sub: %v", err)
	}
	_, out, err := st(context.Background(), nil, FSMStateIn{TaskID: 43, To: "done", RequestID: "d1", Repo: ".."})
	if err != nil {
		t.Fatalf("done sub: %v", err)
	}
	res := out.(map[string]any)
	sv, ok := res["step_trajectory"].(map[string]any)
	if !ok {
		t.Fatalf("done of an epic subtask must carry step_trajectory: %+v", res)
	}
	if sv["epic_task_id"] != 42 || sv["advisory"] != true {
		t.Fatalf("step verdict: %+v", sv)
	}
	if head, _ := sv["head"].(string); len(head) != 40 {
		t.Fatalf("step head must be a commit sha: %v", sv["head"])
	}

	// Second subtask done: the step chain continues from step 1.
	if _, _, err := claim(context.Background(), nil, ClaimTaskIn{TaskID: 44, RequestID: "c2"}); err != nil {
		t.Fatalf("claim sub 2: %v", err)
	}
	if _, _, err := submit(context.Background(), nil, SubmitForReviewIn{TaskID: 44, RequestID: "s2", Repo: ".."}); err != nil {
		t.Fatalf("submit sub 2: %v", err)
	}
	_, out, err = st(context.Background(), nil, FSMStateIn{TaskID: 44, To: "done", RequestID: "d2", Repo: ".."})
	if err != nil {
		t.Fatalf("done sub 2: %v", err)
	}
	sv2, ok := out.(map[string]any)["step_trajectory"].(map[string]any)
	if !ok {
		t.Fatalf("second done must carry step_trajectory: %+v", out)
	}
	if sv2["epic_task_id"] != 42 {
		t.Fatalf("second step verdict: %+v", sv2)
	}
}

func TestDoneNonEpicNoStepVerdict(t *testing.T) {
	r := fsmTestRegistry(t, map[string]any{"id": float64(42), "title": "plain", "project_id": float64(8), "done": false})
	claim := handleClaimTask(r)
	submit := handleSubmitForReview(r)
	st := handleFSMState(r)
	if _, _, err := claim(context.Background(), nil, ClaimTaskIn{TaskID: 42, RequestID: "c1"}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, _, err := submit(context.Background(), nil, SubmitForReviewIn{TaskID: 42, RequestID: "s1", Repo: ".."}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	_, out, err := st(context.Background(), nil, FSMStateIn{TaskID: 42, To: "done", RequestID: "d1"})
	if err != nil {
		t.Fatalf("done: %v", err)
	}
	if _, ok := out.(map[string]any)["step_trajectory"]; ok {
		t.Fatalf("non-epic done must not carry step_trajectory: %+v", out)
	}
}

// fakeTrajMMU records the trajectory pages the handlers touch.
type fakeTrajMMU struct {
	pinned  []string
	drifted []string
}

func (f *fakeTrajMMU) PinEpicTarget(_ context.Context, _, pageKey, _ string) error {
	f.pinned = append(f.pinned, pageKey)
	return nil
}

func (f *fakeTrajMMU) RecordDriftPage(_ context.Context, _, pageKey, _ string) error {
	f.drifted = append(f.drifted, pageKey)
	return nil
}

func TestClaimEpicPinsTargetPage(t *testing.T) {
	epic := map[string]any{
		"id": float64(42), "title": "epic title", "project_id": float64(8), "done": false,
		"related_tasks": map[string]any{
			"subtask": []any{map[string]any{"id": float64(43), "title": "sub"}},
		},
	}
	r := fsmTestRegistry(t, epic)
	fake := &fakeTrajMMU{}
	r.SetTrajectoryMMU(fake)
	claim := handleClaimTask(r)
	ctx := context.WithValue(context.Background(), sessionIDKey, "sess-1")
	if _, _, err := claim(ctx, nil, ClaimTaskIn{TaskID: 42, RequestID: "r1", Repo: ".."}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(fake.pinned) != 1 || fake.pinned[0] != "task-42" {
		t.Fatalf("epic target must be pinned at claim: %v", fake.pinned)
	}

	// No MMU wired / no session → silent no-op (degrade contract).
	r2 := fsmTestRegistry(t, epic)
	if _, _, err := handleClaimTask(r2)(context.Background(), nil, ClaimTaskIn{TaskID: 42, RequestID: "r1", Repo: ".."}); err != nil {
		t.Fatalf("claim without MMU: %v", err)
	}
}

func TestTrajectoryHintsFromGraph(t *testing.T) {
	r := trajectoryTestRegistry(t)
	api, err := r.clientFor("")
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	hints := r.trajectoryHints(context.Background(), api, 42)
	if len(hints) != 2 {
		t.Fatalf("hints = %v, want the 2 subtasks", hints)
	}
	if hints[0]["relation"] != "subtask" || hints[0]["task_id"] != int64(43) {
		t.Fatalf("hint content: %+v", hints[0])
	}
	// mmu_status counter (card #1699 AC): a non-empty hints answer is
	// counted as "drift closed with hints".
	if r.trajHinted.Load() != 1 {
		t.Fatalf("drifts_hinted counter = %d, want 1", r.trajHinted.Load())
	}
}
