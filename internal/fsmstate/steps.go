package fsmstate

import (
	"context"
	"database/sql"
	"fmt"
)

// Step is one recorded position on an epic's trajectory: a subtask
// closed at a commit (card #1696). The chain of steps from the epic's
// baseline is the observed movement the per-step operator diffs against.
type Step struct {
	EpicTaskID int    `json:"epic_task_id"`
	TaskID     int    `json:"task_id"`
	SHA        string `json:"sha"`
	CreatedAt  string `json:"created_at"`
}

// LastStep returns the most recent recorded step of an epic,
// ok=false when the epic has no steps yet (the next step diffs from
// the epic's baseline).
func (s *Store) LastStep(ctx context.Context, instance string, epicTaskID int) (Step, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT epic_task_id, task_id, sha, created_at FROM trajectory_steps
		 WHERE instance = ? AND epic_task_id = ?
		 ORDER BY id DESC LIMIT 1`,
		instance, epicTaskID)
	var st Step
	err := row.Scan(&st.EpicTaskID, &st.TaskID, &st.SHA, &st.CreatedAt)
	if err == sql.ErrNoRows {
		return Step{}, false, nil
	}
	if err != nil {
		return Step{}, false, fmt.Errorf("fsmstate: last step epic %d: %w", epicTaskID, err)
	}
	return st, true, nil
}

// RecordStep appends a step to the epic's trajectory and returns it.
// Steps are append-only history: the per-step diff of a new step runs
// against the previous step's SHA (or the epic baseline when none).
func (s *Store) RecordStep(ctx context.Context, instance string, epicTaskID, taskID int, sha string) (Step, error) {
	ts := now()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO trajectory_steps (instance, epic_task_id, task_id, sha, created_at) VALUES (?, ?, ?, ?, ?)`,
		instance, epicTaskID, taskID, sha, ts)
	if err != nil {
		return Step{}, fmt.Errorf("fsmstate: record step epic %d task %d: %w", epicTaskID, taskID, err)
	}
	return Step{EpicTaskID: epicTaskID, TaskID: taskID, SHA: sha, CreatedAt: ts}, nil
}
