package mmu

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	// Pure-Go SQLite driver, registered as "sqlite" (ADR 0004).
	_ "modernc.org/sqlite" //nolint:revive // driver side-effect registration
)

// PageState is the session-local lifecycle state of a page in the
// registry (SEMANTIC-MMC stage 2): requested = the agent asked for it,
// pinned = it survived eviction, evicted = it was demoted/dropped.
type PageState string

const (
	StateRequested PageState = "requested"
	StatePinned    PageState = "pinned"
	StateEvicted   PageState = "evicted"
)

// Validate reports whether s is a defined page state.
func (s PageState) Validate() error {
	switch s {
	case StateRequested, StatePinned, StateEvicted:
		return nil
	case "":
		return errors.New("mmu: page state is empty (want requested|pinned|evicted)")
	default:
		return fmt.Errorf("mmu: unknown page state %q", string(s))
	}
}

// PageRegistry is the persistent session page registry (card MMU-2.1):
// which sessions touched which pages and in what state. One SQLite file
// per instance by the fsmstate pattern (<state>/mmu/<instance>.db); it
// survives process restarts so fault statistics outlive sessions.
//
// The registry never talks to Qdrant: it is the fault-detection ledger,
// not a second projection.
type PageRegistry struct {
	db *sql.DB
}

// OpenPageRegistry opens (creating if needed) the registry at path.
// Missing parent directories are created, so wiring can pass the final
// path directly.
func OpenPageRegistry(path string) (*PageRegistry, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("mmu: registry dir %s: %w", dir, err)
		}
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("mmu: open registry %s: %w", path, err)
	}
	r := &PageRegistry{db: db}
	if err := r.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return r, nil
}

// Close closes the registry.
func (r *PageRegistry) Close() error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.Close()
}

func (r *PageRegistry) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS page_access (
    session_id  TEXT NOT NULL,
    page_key    TEXT NOT NULL,
    state       TEXT NOT NULL,
    tool        TEXT NOT NULL DEFAULT '',
    accesses    INTEGER NOT NULL DEFAULT 1,
    last_access TEXT NOT NULL,
    PRIMARY KEY (session_id, page_key)
);
CREATE TABLE IF NOT EXISTS faults (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id  TEXT NOT NULL,
    page_key    TEXT NOT NULL,
    tool        TEXT NOT NULL DEFAULT '',
    active_task INTEGER NOT NULL DEFAULT 0,
    created_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_faults_session ON faults (session_id);
CREATE TABLE IF NOT EXISTS working_set (
    session_id TEXT NOT NULL,
    page_key   TEXT NOT NULL,
    reason     TEXT NOT NULL,
    added_at   TEXT NOT NULL,
    PRIMARY KEY (session_id, page_key)
);
CREATE INDEX IF NOT EXISTS idx_working_set_session ON working_set (session_id);
CREATE TABLE IF NOT EXISTS ws_stats (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    metric     TEXT NOT NULL,
    value      INTEGER NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ws_stats_session ON ws_stats (session_id);
CREATE TABLE IF NOT EXISTS access_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    page_key   TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_access_log_session ON access_log (session_id);
CREATE TABLE IF NOT EXISTS prefetches (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    page_key   TEXT NOT NULL,
    task_id    INTEGER NOT NULL DEFAULT 0,
    why        TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_prefetches_session ON prefetches (session_id);`
	if _, err := r.db.Exec(schema); err != nil {
		return fmt.Errorf("mmu: registry migrate: %w", err)
	}
	return nil
}

// PageAccess is one session↔page row.
type PageAccess struct {
	SessionID  string    `json:"session_id"`
	PageKey    string    `json:"page_key"`
	State      PageState `json:"state"`
	Tool       string    `json:"tool"`
	Accesses   int64     `json:"accesses"`
	LastAccess string    `json:"last_access"`
}

// RecordPageAccess upserts an access: repeated accesses of the same
// (session, page) bump the counter and last_access; the state is
// overwritten (the latest transition wins). tool records the calling
// tool for the fault statistics of stages 4–6.
func (r *PageRegistry) RecordPageAccess(ctx context.Context, sessionID, pageKey, state, tool string) error {
	if err := PageState(state).Validate(); err != nil {
		return err
	}
	if sessionID == "" || pageKey == "" {
		return errors.New("mmu: registry access needs session_id and page_key")
	}
	if r == nil || r.db == nil {
		return errors.New("mmu: registry is closed")
	}
	_, err := r.db.ExecContext(ctx, `
INSERT INTO page_access (session_id, page_key, state, tool, accesses, last_access)
VALUES (?, ?, ?, ?, 1, ?)
ON CONFLICT (session_id, page_key) DO UPDATE SET
    state = excluded.state,
    tool = excluded.tool,
    accesses = page_access.accesses + 1,
    last_access = excluded.last_access`,
		sessionID, pageKey, state, tool, nowRFC3339())
	if err != nil {
		return fmt.Errorf("mmu: record access: %w", err)
	}
	return nil
}

// ListBySession returns the session's rows, most recently accessed
// first. Isolation is by session_id: no other session's rows leak.
func (r *PageRegistry) ListBySession(ctx context.Context, sessionID string) ([]PageAccess, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("mmu: registry is closed")
	}
	rows, err := r.db.QueryContext(ctx, `
SELECT session_id, page_key, state, tool, accesses, last_access
FROM page_access WHERE session_id = ? ORDER BY last_access DESC, rowid DESC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("mmu: list session: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []PageAccess
	for rows.Next() {
		var a PageAccess
		if err := rows.Scan(&a.SessionID, &a.PageKey, &a.State, &a.Tool, &a.Accesses, &a.LastAccess); err != nil {
			return nil, fmt.Errorf("mmu: scan access: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountBySession returns the number of distinct pages in the session.
func (r *PageRegistry) CountBySession(ctx context.Context, sessionID string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("mmu: registry is closed")
	}
	var n int64
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM page_access WHERE session_id = ?`, sessionID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("mmu: count session: %w", err)
	}
	return n, nil
}

// DeleteSession removes the session's rows (session teardown); unknown
// sessions are a no-op. The working set goes with it — it is
// session-scoped; the fault and ws_stats journals are kept (history
// outlives sessions).
func (r *PageRegistry) DeleteSession(ctx context.Context, sessionID string) error {
	if r == nil || r.db == nil {
		return errors.New("mmu: registry is closed")
	}
	for _, stmt := range []string{
		`DELETE FROM page_access WHERE session_id = ?`,
		`DELETE FROM working_set WHERE session_id = ?`,
	} {
		if _, err := r.db.ExecContext(ctx, stmt, sessionID); err != nil {
			return fmt.Errorf("mmu: delete session: %w", err)
		}
	}
	return nil
}

// MarkPageState sets the page's lifecycle state without counting an
// access (eviction and pinning are transitions, not requests). A
// missing row is inserted with accesses = 0.
func (r *PageRegistry) MarkPageState(ctx context.Context, sessionID, pageKey string, state PageState) error {
	if err := state.Validate(); err != nil {
		return err
	}
	if sessionID == "" || pageKey == "" {
		return errors.New("mmu: mark state needs session_id and page_key")
	}
	if r == nil || r.db == nil {
		return errors.New("mmu: registry is closed")
	}
	_, err := r.db.ExecContext(ctx, `
INSERT INTO page_access (session_id, page_key, state, accesses, last_access)
VALUES (?, ?, ?, 0, ?)
ON CONFLICT (session_id, page_key) DO UPDATE SET
    state = excluded.state,
    last_access = excluded.last_access`,
		sessionID, pageKey, string(state), nowRFC3339())
	if err != nil {
		return fmt.Errorf("mmu: mark state: %w", err)
	}
	return nil
}

// accessRow returns the session's row for a page; nil when absent.
func (r *PageRegistry) accessRow(ctx context.Context, sessionID, pageKey string) (*PageAccess, error) {
	var a PageAccess
	err := r.db.QueryRowContext(ctx, `
SELECT session_id, page_key, state, tool, accesses, last_access
FROM page_access WHERE session_id = ? AND page_key = ?`, sessionID, pageKey).
		Scan(&a.SessionID, &a.PageKey, &a.State, &a.Tool, &a.Accesses, &a.LastAccess)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mmu: access row: %w", err)
	}
	return &a, nil
}

// insertFault appends a fault event to the journal.
func (r *PageRegistry) insertFault(ctx context.Context, e FaultEvent) error {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO faults (session_id, page_key, tool, active_task, created_at)
VALUES (?, ?, ?, ?, ?)`, e.SessionID, e.PageKey, e.Tool, e.ActiveTask, e.DetectedAt)
	if err != nil {
		return fmt.Errorf("mmu: insert fault: %w", err)
	}
	return nil
}

// accessLogCap bounds the per-session access log: it feeds the
// prefetch-usefulness window (card MMU-4.3), which only ever looks k
// steps back, so older rows are dead weight.
const accessLogCap = 1000

// insertAccessLog appends one raw access row (every Observe, fault or
// not) and prunes the session's log beyond the cap. The ordered log is
// what makes "requested within the next k steps" decidable.
func (r *PageRegistry) insertAccessLog(ctx context.Context, sessionID, pageKey string) error {
	if _, err := r.db.ExecContext(ctx, `
INSERT INTO access_log (session_id, page_key, created_at) VALUES (?, ?, ?)`,
		sessionID, pageKey, nowRFC3339()); err != nil {
		return fmt.Errorf("mmu: access log insert: %w", err)
	}
	_, err := r.db.ExecContext(ctx, `
DELETE FROM access_log WHERE session_id = ? AND id NOT IN (
    SELECT id FROM access_log WHERE session_id = ? ORDER BY id DESC LIMIT ?
)`, sessionID, sessionID, accessLogCap)
	if err != nil {
		return fmt.Errorf("mmu: access log prune: %w", err)
	}
	return nil
}

// insertPrefetch journals one prefetch decision (card MMU-4.3): the
// usefulness aggregate is computed from this journal, never guessed.
func (r *PageRegistry) insertPrefetch(ctx context.Context, sessionID, pageKey string, taskID int64, why string) error {
	_, err := r.db.ExecContext(ctx, `
INSERT INTO prefetches (session_id, page_key, task_id, why, created_at)
VALUES (?, ?, ?, ?, ?)`, sessionID, pageKey, taskID, why, nowRFC3339())
	if err != nil {
		return fmt.Errorf("mmu: insert prefetch: %w", err)
	}
	return nil
}

func nowRFC3339() string {
	// Nanosecond precision: accesses within one second must keep a
	// deterministic recency order.
	return time.Now().UTC().Format(time.RFC3339Nano)
}
