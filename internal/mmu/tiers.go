package mmu

import (
	"context"
	"fmt"
	"sync"

	"viktor/internal/memory"
)

// TierOps adds promotion and eviction over an existing store
// (SEMANTIC-MMC stage 1, card MMU-1.2). A tier transition is a payload
// update on the point — no point moves, no copies (ADR 0005).
type TierOps struct {
	s *Store

	mu sync.Mutex
	// transitions counts tier changes by "<from>-><to>" for the
	// statistics the stage-4/6 experiments consume.
	transitions map[string]uint64
}

// NewTierOps wraps a store. nil store panics by contract (programming
// error, not a runtime condition).
func NewTierOps(s *Store) *TierOps {
	return &TierOps{s: s, transitions: map[string]uint64{}}
}

// record logs a transition; unknown previous tier (fresh write) logs
// "new-><to>".
func (t *TierOps) record(from, to Tier) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if from == "" {
		from = "new"
	}
	t.transitions[string(from)+"->"+string(to)]++
}

// Counters returns a snapshot of tier transition counters keyed by
// "<from>-><to>".
func (t *TierOps) Counters() map[string]uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]uint64, len(t.transitions))
	for k, v := range t.transitions {
		out[k] = v
	}
	return out
}

// setTier moves a page to the tier and records the transition. The
// previous tier is read back so counters reflect reality, not intent.
func (t *TierOps) setTier(ctx context.Context, key string, to Tier) error {
	if err := to.Validate(); err != nil {
		return err
	}
	if err := t.s.EnsureCollection(ctx); err != nil {
		return err
	}
	prev, err := t.s.GetPages(ctx, Filter{Keys: []string{key}}, 1)
	if err != nil {
		return err
	}
	var from Tier
	if len(prev) == 1 {
		from = prev[0].Tier
		if from == to {
			return nil // no-op transition: not counted, not written
		}
	}
	if err := t.s.store.SetPayload(ctx, t.s.cfg.Collection,
		map[string]any{pkTier: string(to)},
		[]uint64{PageID(t.s.cfg.Instance, key)}); err != nil {
		return fmt.Errorf("mmu: set tier %s for %s: %w", to, key, err)
	}
	t.record(from, to)
	return nil
}

// Promote moves the page to the given tier (typically cached/pinned).
func (t *TierOps) Promote(ctx context.Context, key string, to Tier) error {
	if t.s.cfg.QdrantURL == "" {
		return ErrNotConfigured
	}
	return t.setTier(ctx, key, to)
}

// Evict demotes the page to cold. Evicted pages stay in the collection
// (fault-detection needs them, card MMU-2.2); removal is DeletePages.
func (t *TierOps) Evict(ctx context.Context, key string) error {
	if t.s.cfg.QdrantURL == "" {
		return ErrNotConfigured
	}
	return t.setTier(ctx, key, TierCold)
}

// EvictionCandidates returns up to limit pages eligible for eviction —
// pinned pages are never candidates (SEMANTIC-MMC: eviction picks only
// from tier != pinned). Ordered cheapest-first is not guaranteed by
// scroll; callers rank (recovery_cost, card MMU-6.1).
func (t *TierOps) EvictionCandidates(ctx context.Context, limit int) ([]Page, error) {
	if t.s.cfg.QdrantURL == "" {
		return nil, ErrNotConfigured
	}
	if limit <= 0 {
		limit = 100
	}
	points, err := t.s.store.ScrollByFilter(ctx, t.s.cfg.Collection, &memory.SearchFilter{
		MustNot: []map[string]any{
			{"key": pkTier, "match": map[string]any{"value": string(TierPinned)}},
		},
	}, limit)
	if err != nil {
		return nil, fmt.Errorf("mmu: eviction candidates: %w", err)
	}
	out := make([]Page, 0, len(points))
	for _, p := range points {
		if pg, ok := pageFromPoint(p); ok {
			out = append(out, pg)
		}
	}
	return out, nil
}
