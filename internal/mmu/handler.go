package mmu

import (
	"context"
	"log/slog"
)

// FaultHandler is the stage-2 composition point (card MMU-2.3):
// detection (FaultDetector) → auto-pin (TierOps) → journal (FaultJournal).
// Each side effect is best-effort: a broken Qdrant or tracker must not
// mask the fault or break the caller — the SQLite ledger is already
// written by the detector before the handler runs.
type FaultHandler struct {
	detector *FaultDetector
	tiers    *TierOps
	journal  *FaultJournal
	logger   *slog.Logger
}

// NewFaultHandler wires the handler; tiers and journal may be nil
// (feature off for that side effect).
func NewFaultHandler(d *FaultDetector, t *TierOps, j *FaultJournal, logger *slog.Logger) *FaultHandler {
	return &FaultHandler{detector: d, tiers: t, journal: j, logger: logger}
}

// OnAccess observes a page access; on a fault it pins the page for the
// session (fault-driven pinning: a re-requested page is hot by
// definition) and journals the event to Vikunja. Returns the event and
// whether it was a fault. Errors of the side effects are logged, not
// returned — the detection result is already durable in SQLite.
func (h *FaultHandler) OnAccess(ctx context.Context, sessionID, pageKey, tool string, activeTask int64) (FaultEvent, bool, error) {
	event, fault, err := h.detector.Observe(ctx, sessionID, pageKey, tool, activeTask)
	if err != nil || !fault {
		return event, fault, err
	}
	if h.tiers != nil {
		if perr := h.tiers.Promote(ctx, pageKey, TierPinned); perr != nil {
			h.log(ctx, "mmu auto-pin failed", "page", pageKey, "error", perr.Error())
		}
	}
	if h.journal != nil {
		if _, jerr := h.journal.RecordFault(ctx, event); jerr != nil {
			h.log(ctx, "mmu fault journal failed", "page", pageKey, "error", jerr.Error())
		}
	}
	return event, fault, nil
}

func (h *FaultHandler) log(ctx context.Context, msg string, args ...string) {
	if h.logger == nil {
		return
	}
	attrs := make([]slog.Attr, 0, len(args)/2)
	for i := 0; i+1 < len(args); i += 2 {
		attrs = append(attrs, slog.String(args[i], args[i+1]))
	}
	h.logger.LogAttrs(ctx, slog.LevelWarn, msg, attrs...)
}
