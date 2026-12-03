package mmu

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Working-set entry reasons (card MMU-3.1). A page enters the working
// set because it was faulted in (re-requested after eviction), pinned,
// explicitly attached by the agent, or prefetched (stage 4).
const (
	ReasonFault    = "fault"
	ReasonPin      = "pin"
	ReasonManual   = "manual"
	ReasonPrefetch = "prefetch"
)

// workingSetReasons is the closed set of valid reasons; unknown reasons
// would make the working-set vitrine in Vikunja unreadable.
var workingSetReasons = map[string]struct{}{
	ReasonFault:    {},
	ReasonPin:      {},
	ReasonManual:   {},
	ReasonPrefetch: {},
}

// MetricWorkingSetSize is the name of the size metric recorded into the
// statistics journal after every working-set mutation.
const MetricWorkingSetSize = "working_set_size"

// WorkingSetEntry is one page of a session's working set.
type WorkingSetEntry struct {
	SessionID string `json:"session_id"`
	PageKey   string `json:"page_key"`
	Reason    string `json:"reason"`
	AddedAt   string `json:"added_at"`
}

// WorkingSetStat is one row of the statistics journal: a metric
// snapshot for a session.
type WorkingSetStat struct {
	SessionID string `json:"session_id"`
	Metric    string `json:"metric"`
	Value     int64  `json:"value"`
	CreatedAt string `json:"created_at"`
}

// AddToWorkingSet upserts the page into the session's working set with
// the entry reason. The first AddedAt wins (membership time is stable
// across re-adds); a re-add may update the reason (e.g. manual → fault).
//
// Link with the page registry: a page with no registry row is seeded
// there as requested, so the working set and the fault-detection ledger
// never disagree about membership. An existing row's state is left
// untouched (pinning must not be downgraded).
func (r *PageRegistry) AddToWorkingSet(ctx context.Context, sessionID, pageKey, reason string) error {
	if _, ok := workingSetReasons[reason]; !ok {
		return fmt.Errorf("mmu: working set reason %q (want fault|pin|manual|prefetch)", reason)
	}
	if sessionID == "" || pageKey == "" {
		return errors.New("mmu: working set add needs session_id and page_key")
	}
	if r == nil || r.db == nil {
		return errors.New("mmu: registry is closed")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mmu: working set add: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO working_set (session_id, page_key, reason, added_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (session_id, page_key) DO UPDATE SET reason = excluded.reason`,
		sessionID, pageKey, reason, nowRFC3339()); err != nil {
		return fmt.Errorf("mmu: working set add: %w", err)
	}
	// Seed the registry row only when the page is unknown there.
	var one int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM page_access WHERE session_id = ? AND page_key = ?`, sessionID, pageKey).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO page_access (session_id, page_key, state, last_access) VALUES (?, ?, ?, ?)`,
			sessionID, pageKey, string(StateRequested), nowRFC3339()); err != nil {
			return fmt.Errorf("mmu: working set seed registry: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("mmu: working set lookup: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mmu: working set add: %w", err)
	}
	return r.recordWSStat(ctx, sessionID)
}

// RemoveFromWorkingSet drops the page from the working set; unknown
// pages are a no-op.
func (r *PageRegistry) RemoveFromWorkingSet(ctx context.Context, sessionID, pageKey string) error {
	if sessionID == "" || pageKey == "" {
		return errors.New("mmu: working set remove needs session_id and page_key")
	}
	if r == nil || r.db == nil {
		return errors.New("mmu: registry is closed")
	}
	if _, err := r.db.ExecContext(ctx,
		`DELETE FROM working_set WHERE session_id = ? AND page_key = ?`, sessionID, pageKey); err != nil {
		return fmt.Errorf("mmu: working set remove: %w", err)
	}
	return r.recordWSStat(ctx, sessionID)
}

// WorkingSet returns the session's working set, newest additions first.
func (r *PageRegistry) WorkingSet(ctx context.Context, sessionID string) ([]WorkingSetEntry, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("mmu: registry is closed")
	}
	rows, err := r.db.QueryContext(ctx, `
SELECT session_id, page_key, reason, added_at
FROM working_set WHERE session_id = ? ORDER BY rowid DESC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("mmu: working set list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []WorkingSetEntry
	for rows.Next() {
		var e WorkingSetEntry
		if err := rows.Scan(&e.SessionID, &e.PageKey, &e.Reason, &e.AddedAt); err != nil {
			return nil, fmt.Errorf("mmu: scan working set: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// WorkingSetSize returns the working-set size metric for the session —
// the number of resident pages it holds.
func (r *PageRegistry) WorkingSetSize(ctx context.Context, sessionID string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("mmu: registry is closed")
	}
	var n int64
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM working_set WHERE session_id = ?`, sessionID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("mmu: working set size: %w", err)
	}
	return n, nil
}

// ClearWorkingSet empties the session's working set (session teardown
// or explicit reset); unknown sessions are a no-op. The statistics
// journal is intentionally kept: history outlives the set.
func (r *PageRegistry) ClearWorkingSet(ctx context.Context, sessionID string) error {
	if r == nil || r.db == nil {
		return errors.New("mmu: registry is closed")
	}
	if _, err := r.db.ExecContext(ctx,
		`DELETE FROM working_set WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("mmu: working set clear: %w", err)
	}
	return r.recordWSStat(ctx, sessionID)
}

// WorkingSetStats returns the session's metric journal, newest first;
// limit ≤ 0 means the default 100.
func (r *PageRegistry) WorkingSetStats(ctx context.Context, sessionID string, limit int) ([]WorkingSetStat, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("mmu: registry is closed")
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.QueryContext(ctx, `
SELECT session_id, metric, value, created_at
FROM ws_stats WHERE session_id = ? ORDER BY id DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, fmt.Errorf("mmu: working set stats: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []WorkingSetStat
	for rows.Next() {
		var s WorkingSetStat
		if err := rows.Scan(&s.SessionID, &s.Metric, &s.Value, &s.CreatedAt); err != nil {
			return nil, fmt.Errorf("mmu: scan working set stat: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// recordWSStat appends a working_set_size snapshot to the statistics
// journal — the "размер рабочего набора" metric of card MMU-3.1.
func (r *PageRegistry) recordWSStat(ctx context.Context, sessionID string) error {
	var n int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM working_set WHERE session_id = ?`, sessionID).Scan(&n); err != nil {
		return fmt.Errorf("mmu: working set stat size: %w", err)
	}
	_, err := r.db.ExecContext(ctx, `
INSERT INTO ws_stats (session_id, metric, value, created_at) VALUES (?, ?, ?, ?)`,
		sessionID, MetricWorkingSetSize, n, nowRFC3339())
	if err != nil {
		return fmt.Errorf("mmu: working set stat insert: %w", err)
	}
	return nil
}
