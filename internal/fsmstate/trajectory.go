package fsmstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// Trajectory is the persisted trajectory state of an epic task
// (ADR 0006, card #1694): the baseline commit SHA captured at claim
// time and a snapshot of the epic's target anchors. An empty
// BaselineSHA means the baseline could not be resolved at claim time
// (degradation, advisory): consumers must treat it as unsupported
// rather than an error.
type Trajectory struct {
	Instance    string   `json:"instance"`
	TaskID      int      `json:"task_id"`
	BaselineSHA string   `json:"baseline_sha"`
	Repo        string   `json:"repo,omitempty"`
	Anchors     []string `json:"anchors"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
}

// SetTrajectory records (or refreshes) the trajectory of an epic task.
// The baseline SHA, repo and created_at are frozen at the first record:
// re-claims update the anchors snapshot (the target evolves with the
// epic's description, ADR 0006 §4) but never move the baseline — the
// baseline is the start of the work, not of the current claim.
func (s *Store) SetTrajectory(ctx context.Context, instance string, taskID int, baselineSHA, repo string, anchors []string) (Trajectory, error) {
	if anchors == nil {
		anchors = []string{}
	}
	blob, err := json.Marshal(anchors)
	if err != nil {
		return Trajectory{}, fmt.Errorf("fsmstate: trajectory anchors task %d: %w", taskID, err)
	}
	ts := now()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO trajectory (instance, task_id, baseline_sha, repo, anchors, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(instance, task_id) DO UPDATE SET anchors = excluded.anchors, updated_at = excluded.updated_at`,
		instance, taskID, baselineSHA, repo, string(blob), ts, ts)
	if err != nil {
		return Trajectory{}, fmt.Errorf("fsmstate: set trajectory task %d: %w", taskID, err)
	}
	tr, _, err := s.GetTrajectory(ctx, instance, taskID)
	return tr, err
}

// GetTrajectory returns the trajectory of a task, ok=false when the
// task has no recorded trajectory (non-epic tasks never get one).
func (s *Store) GetTrajectory(ctx context.Context, instance string, taskID int) (Trajectory, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT instance, task_id, baseline_sha, repo, anchors, created_at, updated_at FROM trajectory
		 WHERE instance = ? AND task_id = ?`,
		instance, taskID)
	var tr Trajectory
	var blob string
	err := row.Scan(&tr.Instance, &tr.TaskID, &tr.BaselineSHA, &tr.Repo, &blob, &tr.CreatedAt, &tr.UpdatedAt)
	if err == sql.ErrNoRows {
		return Trajectory{}, false, nil
	}
	if err != nil {
		return Trajectory{}, false, fmt.Errorf("fsmstate: get trajectory task %d: %w", taskID, err)
	}
	tr.Anchors = []string{}
	if blob != "" {
		if err := json.Unmarshal([]byte(blob), &tr.Anchors); err != nil {
			return Trajectory{}, false, fmt.Errorf("fsmstate: decode trajectory anchors task %d: %w", taskID, err)
		}
	}
	return tr, true, nil
}
