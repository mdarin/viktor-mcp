package mmu

import (
	"context"
	"fmt"
)

// DefaultUsefulnessWindow is the k of "requested within the next k
// steps" (card MMU-4.3): how many subsequent session accesses count as
// the window in which a prefetched page must be really requested to
// prove its prefetch useful.
const DefaultUsefulnessWindow = 10

// PrefetchEntry is one journaled prefetch decision with its measured
// usefulness.
type PrefetchEntry struct {
	PageKey   string `json:"page_key"`
	TaskID    int64  `json:"task_id"`
	Why       string `json:"why"`
	CreatedAt string `json:"created_at"`
	// Used states the verdict: true = the page was really requested
	// within k steps after the prefetch; false = the window closed (or
	// is still open) without a request.
	Used  bool `json:"used"`
	Steps int  `json:"steps"` // the request's rank among post-prefetch accesses
}

// PrefetchReport is the honest-usefulness aggregate (card MMU-4.3):
// how many prefetches paid off — the base data for the MMU-6.4
// experiment, computed from journals, never presumed.
type PrefetchReport struct {
	SessionID string          `json:"session_id"`
	K         int             `json:"k"`
	Total     int             `json:"total"`
	Useful    int             `json:"useful"`
	Unused    int             `json:"unused"`  // window closed without a request
	Pending   int             `json:"pending"` // fewer than k steps since
	Entries   []PrefetchEntry `json:"entries"`
	// Faults counts the session's page faults — pages that had to be
	// re-fetched the hard way.
	Faults int64 `json:"faults"`
	// HitRateContribution is a proxy: useful prefetches divided by
	// (useful + faults) — every useful prefetch is a request served
	// warm that would otherwise likely have faulted. It becomes a real
	// hit-rate delta only in the A/B experiment (MMU-6.4).
	HitRateContribution float64 `json:"hit_rate_contribution"`
}

// PrefetchReport computes the usefulness of the session's journaled
// prefetches against its access log: a prefetch of page P at time T is
// useful when the first post-T request of P ranks within the first k
// post-T requests of the session. Verdicts: useful / unused (window
// closed) / pending (fewer than k steps elapsed).
func (r *PageRegistry) PrefetchReport(ctx context.Context, sessionID string, k int) (*PrefetchReport, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("mmu: registry is closed")
	}
	if k <= 0 {
		k = DefaultUsefulnessWindow
	}
	rep := &PrefetchReport{SessionID: sessionID, K: k}

	rows, err := r.db.QueryContext(ctx, `
SELECT page_key, task_id, why, created_at
FROM prefetches WHERE session_id = ? ORDER BY id ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("mmu: prefetch report: %w", err)
	}
	type pre struct {
		page, why, at string
		taskID        int64
	}
	var pres []pre
	for rows.Next() {
		var p pre
		if err := rows.Scan(&p.page, &p.taskID, &p.why, &p.at); err != nil {
			return nil, fmt.Errorf("mmu: scan prefetch: %w", err)
		}
		pres = append(pres, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rep.Total = len(pres)

	// The session's ordered access log drives all windows.
	logRows, err := r.db.QueryContext(ctx, `
SELECT page_key, created_at FROM access_log
WHERE session_id = ? ORDER BY id ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("mmu: prefetch report log: %w", err)
	}
	defer func() { _ = logRows.Close() }()
	type access struct {
		page, at string
	}
	var logAll []access
	for logRows.Next() {
		var a access
		if err := logRows.Scan(&a.page, &a.at); err != nil {
			return nil, fmt.Errorf("mmu: scan access log: %w", err)
		}
		logAll = append(logAll, a)
	}
	if err := logRows.Err(); err != nil {
		return nil, err
	}

	for _, p := range pres {
		entry := PrefetchEntry{PageKey: p.page, TaskID: p.taskID, Why: p.why, CreatedAt: p.at}
		// Steps after this prefetch, in order.
		steps := 0
		decided := false
		for _, a := range logAll {
			if a.at <= p.at {
				continue // before or at the prefetch instant
			}
			steps++
			if a.page == p.page && steps <= k {
				entry.Used, entry.Steps, decided = true, steps, true
				break
			}
			if steps >= k {
				decided = true // window closed without this page
				break
			}
		}
		switch {
		case entry.Used:
			rep.Useful++
		case decided:
			rep.Unused++
		default:
			rep.Pending++
		}
		rep.Entries = append(rep.Entries, entry)
	}

	var nf error
	rep.Faults, nf = r.countFaults(ctx, sessionID)
	if nf != nil {
		return nil, nf
	}
	if int64(rep.Useful)+rep.Faults > 0 {
		rep.HitRateContribution = float64(rep.Useful) / float64(int64(rep.Useful)+rep.Faults)
	}
	return rep, nil
}

// countFaults is the registry-side fault counter (FaultDetector wraps
// it too); kept here so the report needs no detector.
func (r *PageRegistry) countFaults(ctx context.Context, sessionID string) (int64, error) {
	var n int64
	err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM faults WHERE session_id = ?`, sessionID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("mmu: count faults: %w", err)
	}
	return n, nil
}

// StatusReport assembles the mmu status payload (card MMU-4.3 AC:
// metrics visible in the status report): working set, faults,
// prefetch usefulness. Not-configured store degrades the Qdrant-side
// numbers to zeros without failing the report.
func (r *PageRegistry) StatusReport(ctx context.Context, sessionID string, k int) (map[string]any, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("mmu: registry is closed")
	}
	if sessionID == "" {
		return nil, fmt.Errorf("mmu: status report needs session_id")
	}
	rep, err := r.PrefetchReport(ctx, sessionID, k)
	if err != nil {
		return nil, err
	}
	wsSize, err := r.WorkingSetSize(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"supported":              true,
		"session_id":             sessionID,
		"working_set_size":       wsSize,
		"faults":                 rep.Faults,
		"prefetch_total":         rep.Total,
		"prefetch_useful":        rep.Useful,
		"prefetch_unused":        rep.Unused,
		"prefetch_pending":       rep.Pending,
		"usefulness_window":      rep.K,
		"hit_rate_contribution":  rep.HitRateContribution,
		"prefetches":             rep.Entries,
	}
	return out, nil
}
