package mmu

import (
	"context"
	"fmt"
)

// Trajectory closure (ADR 0006, card #1699): the epic's target page and
// drift events are session pages, so the agent holding a drift signal
// also holds the trajectory context. The registry is the session ledger;
// pages live by the usual access/state machinery.

// EpicTargetKey is the page key of an epic's target (pinned at claim).
func EpicTargetKey(epicTask int64) string {
	return fmt.Sprintf("task-%d", epicTask)
}

// DriftPageKey is the page key of a drift event (fault-like: touched
// when detected, never resident).
func DriftPageKey(kind string, taskID int64) string {
	return fmt.Sprintf("drift-%s-%d", kind, taskID)
}

// PinEpicTarget records the epic's target page access and pins it in
// the session: the trajectory destination must survive eviction while
// the epic is in progress. Idempotent per session.
func (r *PageRegistry) PinEpicTarget(ctx context.Context, sessionID, pageKey, tool string) error {
	if r == nil || r.db == nil {
		return fmt.Errorf("mmu: registry is closed")
	}
	if err := r.RecordPageAccess(ctx, sessionID, pageKey, string(StateRequested), tool); err != nil {
		return err
	}
	return r.MarkPageState(ctx, sessionID, pageKey, StatePinned)
}

// RecordDriftPage records a drift event as a session page access. The
// page stays requested — a drift is a fault signal, not a resident
// target; its content lives in the trajectory journal (card #1697).
func (r *PageRegistry) RecordDriftPage(ctx context.Context, sessionID, pageKey, tool string) error {
	if r == nil || r.db == nil {
		return fmt.Errorf("mmu: registry is closed")
	}
	return r.RecordPageAccess(ctx, sessionID, pageKey, string(StateRequested), tool)
}
