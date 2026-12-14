package tools

import (
	"context"
	"testing"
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
