package mmu

import (
	"context"
	"fmt"
)

// FaultEvent is one detected page fault (SEMANTIC-MMC stage 2): a
// re-request of a page the session had evicted. Detection is external
// and deterministic — a key comparison in the registry, never an LLM
// self-report (the "silent miss" risk of the source document).
type FaultEvent struct {
	SessionID  string `json:"session_id"`
	PageKey    string `json:"page_key"`
	Tool       string `json:"tool"`
	ActiveTask int64  `json:"active_task"`
	DetectedAt string `json:"detected_at"`
}

// FaultDetector watches page accesses and journals faults. It is the
// core of the page fault handler (card MMU-2.2).
//
// Detection signal: the registry row of (session, page) is in state
// evicted when the page is requested again. Tier=cold is deliberately
// NOT a fault signal: a first touch of a resting page is normal warm-up,
// not a miss — keying faults on evicted keeps the event rare and
// meaningful (and the Qdrant round-trip off the hot path).
type FaultDetector struct {
	reg *PageRegistry
}

// NewFaultDetector wraps a registry. The fault journal lives in the
// same SQLite file (reg.migrate provisions it), so statistics survive
// restarts like the access ledger.
func NewFaultDetector(reg *PageRegistry) *FaultDetector {
	return &FaultDetector{reg: reg}
}

// Observe records an access to pageKey and reports (event, true) when
// the access is a page fault: the page was previously evicted in this
// session. On a fault the page flips back to requested — the agent
// re-fetched it — which makes repeated requests after the fault
// idempotent: exactly one event per eviction cycle.
//
// activeTask is the task the session is working on at call time (0 =
// unknown); it lands in the journal for the stage 4–6 statistics.
func (d *FaultDetector) Observe(ctx context.Context, sessionID, pageKey, tool string, activeTask int64) (FaultEvent, bool, error) {
	if d == nil || d.reg == nil {
		return FaultEvent{}, false, fmt.Errorf("mmu: fault detector has no registry")
	}
	if sessionID == "" || pageKey == "" {
		return FaultEvent{}, false, fmt.Errorf("mmu: observe needs session_id and page_key")
	}
	row, err := d.reg.accessRow(ctx, sessionID, pageKey)
	if err != nil {
		return FaultEvent{}, false, err
	}
	if row != nil && row.State == StateEvicted {
		event := FaultEvent{
			SessionID:  sessionID,
			PageKey:    pageKey,
			Tool:       tool,
			ActiveTask: activeTask,
			DetectedAt: nowRFC3339(),
		}
		if err := d.reg.insertFault(ctx, event); err != nil {
			return FaultEvent{}, false, err
		}
		// The fault is itself a request: it lands in the access log so
		// prefetch-usefulness windows see it (card MMU-4.3).
		if err := d.reg.insertAccessLog(ctx, sessionID, pageKey); err != nil {
			return FaultEvent{}, false, err
		}
		// Re-request semantics: the fault resolves itself, so the next
		// access is not a duplicate event (idempotency AC).
		if err := d.reg.MarkPageState(ctx, sessionID, pageKey, StateRequested); err != nil {
			return event, true, err
		}
		return event, true, nil
	}
	if err := d.reg.RecordPageAccess(ctx, sessionID, pageKey, string(StateRequested), tool); err != nil {
		return FaultEvent{}, false, err
	}
	if err := d.reg.insertAccessLog(ctx, sessionID, pageKey); err != nil {
		return FaultEvent{}, false, err
	}
	return FaultEvent{}, false, nil
}

// CountFaults returns the number of fault events for the session.
func (d *FaultDetector) CountFaults(ctx context.Context, sessionID string) (int64, error) {
	if d == nil || d.reg == nil {
		return 0, fmt.Errorf("mmu: fault detector has no registry")
	}
	var n int64
	err := d.reg.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM faults WHERE session_id = ?`, sessionID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("mmu: count faults: %w", err)
	}
	return n, nil
}

// ListFaults returns the session's fault events, newest first.
func (d *FaultDetector) ListFaults(ctx context.Context, sessionID string, limit int) ([]FaultEvent, error) {
	if d == nil || d.reg == nil {
		return nil, fmt.Errorf("mmu: fault detector has no registry")
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.reg.db.QueryContext(ctx, `
SELECT session_id, page_key, tool, active_task, created_at
FROM faults WHERE session_id = ? ORDER BY id DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, fmt.Errorf("mmu: list faults: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []FaultEvent
	for rows.Next() {
		var e FaultEvent
		if err := rows.Scan(&e.SessionID, &e.PageKey, &e.Tool, &e.ActiveTask, &e.DetectedAt); err != nil {
			return nil, fmt.Errorf("mmu: scan fault: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
