package mmu

import (
	"context"
	"log/slog"
	"sort"
)

// MetricRestoreRestored and MetricRestoreMissing name the restore
// metrics journaled into ws_stats: how many working-set pages came back
// resident, and how many were stale (absent from the index).
const (
	MetricRestoreRestored = "restore_restored"
	MetricRestoreMissing  = "restore_missing"
)

// RestoreResult reports one session-restore run.
type RestoreResult struct {
	// Restored are the page keys made resident again, in working-set
	// order (newest first).
	Restored []string `json:"restored"`
	// Missing are the working-set pages absent from the index (expired
	// or evicted for good); they are skipped, not reconstructed.
	Missing []string `json:"missing"`
}

// SessionRestorer rebuilds a session's residency from its working set
// (card MMU-3.3, the stage-3 completion criterion): on session start
// the store's working set is replayed into the tier layer — pages come
// back as cached, pin-reason pages as pinned — instead of being
// reconstructed from the dialogue history.
type SessionRestorer struct {
	reg    *PageRegistry
	store  *Store
	tiers  *TierOps
	logger *slog.Logger
}

// NewSessionRestorer wires the restorer.
func NewSessionRestorer(reg *PageRegistry, store *Store, tiers *TierOps, logger *slog.Logger) *SessionRestorer {
	return &SessionRestorer{reg: reg, store: store, tiers: tiers, logger: logger}
}

// RestoreSession replays the session's working set: every page still
// present in the index is re-tiered (fault/manual/prefetch → cached,
// pin → pinned), its registry state set accordingly; pages missing
// from the index are skipped and journaled. The restore metrics land
// in the ws_stats journal. A not-configured store degrades to an empty
// result (no pages can be restored), mirroring the project-wide
// degrade pattern.
func (s *SessionRestorer) RestoreSession(ctx context.Context, sessionID string) (RestoreResult, error) {
	if s == nil || s.reg == nil || s.store == nil {
		return RestoreResult{}, ErrNotConfigured
	}
	entries, err := s.reg.WorkingSet(ctx, sessionID)
	if err != nil {
		return RestoreResult{}, err
	}
	res := RestoreResult{}
	if len(entries) == 0 {
		return res, nil
	}

	// One index lookup for the whole set.
	keys := make([]string, 0, len(entries))
	for _, e := range entries {
		keys = append(keys, e.PageKey)
	}
	pages, err := s.store.GetPages(ctx, Filter{Keys: keys}, len(keys))
	if err != nil {
		if err == ErrNotConfigured {
			return res, nil
		}
		return RestoreResult{}, err
	}
	resident := make(map[string]Page, len(pages))
	for _, p := range pages {
		resident[p.Key] = p
	}

	for _, e := range entries {
		page, ok := resident[e.PageKey]
		if !ok {
			res.Missing = append(res.Missing, e.PageKey)
			s.log(ctx, "mmu restore: stale page skipped", "page", e.PageKey, "session", sessionID)
			continue
		}
		target := TierCached
		state := StateRequested
		if e.Reason == ReasonPin {
			target = TierPinned
			state = StatePinned
		}
		if page.Tier != target {
			if err := s.tiers.Promote(ctx, e.PageKey, target); err != nil {
				return res, err
			}
		}
		if err := s.reg.MarkPageState(ctx, sessionID, e.PageKey, state); err != nil {
			return res, err
		}
		res.Restored = append(res.Restored, e.PageKey)
	}
	sort.Strings(res.Missing)

	if err := s.journal(ctx, sessionID, MetricRestoreRestored, int64(len(res.Restored))); err != nil {
		return res, err
	}
	return res, s.journal(ctx, sessionID, MetricRestoreMissing, int64(len(res.Missing)))
}

func (s *SessionRestorer) journal(ctx context.Context, sessionID, metric string, value int64) error {
	_, err := s.reg.db.ExecContext(ctx, `
INSERT INTO ws_stats (session_id, metric, value, created_at) VALUES (?, ?, ?, ?)`,
		sessionID, metric, value, nowRFC3339())
	if err != nil {
		return err
	}
	return nil
}

func (s *SessionRestorer) log(ctx context.Context, msg string, args ...string) {
	if s.logger == nil {
		return
	}
	attrs := make([]slog.Attr, 0, len(args)/2)
	for i := 0; i+1 < len(args); i += 2 {
		attrs = append(attrs, slog.String(args[i], args[i+1]))
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, msg, attrs...)
}
