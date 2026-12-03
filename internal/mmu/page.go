// Package mmu implements the mutable, session-scoped semantic MMU layer
// (ADR 0005): "semantic pages" with tiers, created/mutated by the agent
// loop. It is deliberately separate from internal/memory, which stays an
// immutable projection ("disk") — see docs/adr/0005-semantic-mmu.md.
package mmu

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"viktor/internal/memory"
)

// Tier is the emulated memory tier of a page (ADR 0005): Qdrant has no
// per-point residency control, so tiers are a payload field + search
// filters, not real collection moves.
type Tier string

const (
	TierPinned Tier = "pinned" // active working set: never an eviction candidate
	TierCached Tier = "cached" // probable candidate, prefetched or recently used
	TierCold   Tier = "cold"   // default resting state, evictable
)

// Validate reports whether t is one of the defined tiers.
func (t Tier) Validate() error {
	switch t {
	case TierPinned, TierCached, TierCold:
		return nil
	case "":
		return errors.New("mmu: tier is empty (want pinned|cached|cold)")
	default:
		return fmt.Errorf("mmu: unknown tier %q (want pinned|cached|cold)", string(t))
	}
}

// SourceKind narrows where a page came from; recovery_cost heuristics
// (card MMU-6.1) key off it.
type SourceKind string

const (
	SourceTask    SourceKind = "task"    // page backed by a Vikunja task
	SourceTool    SourceKind = "tool"    // page backed by a tool result
	SourceThought SourceKind = "thought" // page backed by a reasoning block
)

// Payload keys stored alongside the vector.
const (
	pkKey          = "key"          // stable page key, e.g. "task-44" / "tool-<hash>"
	pkTaskID       = "task_id"      // join-key to the tracker (ADR 0003 convention)
	pkSessionID    = "session_id"   // owning agent session
	pkTier         = "tier"         // pinned | cached | cold
	pkValidUntil   = "valid_until"  // RFC3339, empty = no expiry
	pkRecoveryCost = "recovery_cost" // heuristic estimate of restore cost
	pkSource       = "source"       // task | tool | thought
	pkTool         = "tool"         // producing tool for tool-result pages
	pkSnippet      = "snippet"      // text preview; full text lives in the vector
	pkCreatedAt    = "created_at"   // RFC3339
)

// Page is one semantic page: the unit the MMU pins, caches and evicts.
// Key is stable within an instance ("<source>-<id>"); the Qdrant point
// id is derived from (instance, key) like memory.pointID.
type Page struct {
	Key          string
	Text         string
	TaskID       int64
	SessionID    string
	Tier         Tier
	ValidUntil   string        // RFC3339 or "" (no expiry)
	RecoveryCost float64       // heuristic units, see card MMU-6.1
	Source       SourceKind
	Tool         string        // producing tool (tool-result pages, MMU-5.1)
	CreatedAt    string        // RFC3339, filled on first upsert when empty
}

// PageID derives the deterministic Qdrant point id from the instance and
// the page key. The "mmu/" prefix namespaces it away from memory point
// ids, so a page and a chunk never collide on the same point.
func PageID(instance, key string) uint64 {
	return memory.FNV64a("mmu/" + instance + "/" + key)
}

// maxSnippet mirrors the memory payload preview: the full text lives in
// the vector only.
const maxSnippet = 280

func snippet(text string) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= maxSnippet {
		return string(runes)
	}
	return string(runes[:maxSnippet]) + "…"
}

// point converts the page to a Qdrant point with the given embedding.
func (p Page) point(instance string, vector []float32) memory.Point {
	return memory.Point{
		ID:     PageID(instance, p.Key),
		Vector: vector,
		Payload: map[string]any{
			pkKey:          p.Key,
			pkTaskID:       p.TaskID,
			pkSessionID:    p.SessionID,
			pkTier:         string(p.Tier),
			pkValidUntil:   p.ValidUntil,
			pkRecoveryCost: p.RecoveryCost,
			pkSource:       string(p.Source),
			pkTool:         p.Tool,
			pkSnippet:      snippet(p.Text),
			pkCreatedAt:    p.CreatedAt,
		},
	}
}

// pageFromPoint restores a page from a stored point; ok=false when the
// payload is not a mmu page (foreign point in the collection).
func pageFromPoint(p memory.Point) (Page, bool) {
	key, _ := p.Payload[pkKey].(string)
	if key == "" {
		return Page{}, false
	}
	pg := Page{Key: key}
	if v, ok := p.Payload[pkTaskID].(float64); ok {
		pg.TaskID = int64(v)
	}
	pg.SessionID, _ = p.Payload[pkSessionID].(string)
	pg.Tier = Tier(p.Payload[pkTier].(string))
	pg.ValidUntil, _ = p.Payload[pkValidUntil].(string)
	if v, ok := p.Payload[pkRecoveryCost].(float64); ok {
		pg.RecoveryCost = v
	}
	pg.Source = SourceKind(p.Payload[pkSource].(string))
	pg.CreatedAt, _ = p.Payload[pkCreatedAt].(string)
	pg.Tool, _ = p.Payload[pkTool].(string)
	if s, ok := p.Payload[pkSnippet].(string); ok {
		pg.Text = s
	}
	return pg, true
}

// Expired reports whether the page's validity window has passed at now.
// Pages without valid_until never expire.
func (p Page) Expired(now time.Time) bool {
	if p.ValidUntil == "" {
		return false
	}
	until, err := time.Parse(time.RFC3339, p.ValidUntil)
	if err != nil {
		return false // malformed deadline: leave the decision to callers
	}
	return now.After(until)
}

// Filter is a payload filter over pages; empty fields are ignored.
type Filter struct {
	TaskID    int64
	SessionID string
	Tier      Tier
	Keys      []string
}

func (f Filter) must() []map[string]any {
	var must []map[string]any
	if f.TaskID != 0 {
		must = append(must, map[string]any{
			"key": pkTaskID, "match": map[string]any{"value": f.TaskID},
		})
	}
	if f.SessionID != "" {
		must = append(must, map[string]any{
			"key": pkSessionID, "match": map[string]any{"value": f.SessionID},
		})
	}
	if f.Tier != "" {
		must = append(must, map[string]any{
			"key": pkTier, "match": map[string]any{"value": string(f.Tier)},
		})
	}
	if len(f.Keys) > 0 {
		vals := make([]string, 0, len(f.Keys))
		for _, k := range f.Keys {
			if k != "" {
				vals = append(vals, k)
			}
		}
		if len(vals) > 0 {
			// Qdrant's MatchInterface rejects arrays under "value" —
			// multi-value match is spelled "any".
			must = append(must, map[string]any{
				"key": pkKey, "match": map[string]any{"any": vals},
			})
		}
	}
	return must
}

// validatePage checks invariants enforced at the mmu boundary so that a
// malformed page can never reach the collection.
func validatePage(p Page) error {
	if strings.TrimSpace(p.Key) == "" {
		return errors.New("mmu: page key is empty")
	}
	if strings.ContainsAny(p.Key, " \t\n/") {
		return fmt.Errorf("mmu: page key %q must not contain whitespace or '/'", p.Key)
	}
	if err := p.Tier.Validate(); err != nil {
		return err
	}
	if p.TaskID < 0 {
		return fmt.Errorf("mmu: negative task_id %d", p.TaskID)
	}
	if p.ValidUntil != "" {
		if _, err := time.Parse(time.RFC3339, p.ValidUntil); err != nil {
			return fmt.Errorf("mmu: valid_until %q is not RFC3339: %w", p.ValidUntil, err)
		}
	}
	return nil
}

// formatCost renders recovery_cost for logs without scientific notation.
func formatCost(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
