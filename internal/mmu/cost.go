package mmu

// Card MMU-6.1: the deterministic recovery-cost model (ADR 0005,
// § Модель recovery_cost). The cost estimates how expensive it is to
// re-materialize a page after eviction, in normalized heuristic
// units ≈ thousands of re-produced characters (a token/time/money
// proxy). The estimate is metadata-only — source kind, size, and the
// restore depth encoded in the base — never an LLM self-report
// (nondeterminism and self-deception are out by revision).

// sourceBase encodes the restore depth per source kind:
//   - task   (1.0): one idempotent GET re-materializes the page;
//   - tool   (3.0): the tool must be re-RUN — arguments need
//     recovering and the call may be slow or side-effecting;
//   - thought (6.0): dialogue/reasoning content is NOT reconstructable
//     from anywhere else — the most expensive kind of loss.
var sourceBase = map[SourceKind]float64{
	SourceTask:    1.0,
	SourceTool:    3.0,
	SourceThought: 6.0,
}

const sourceBaseFallback = 3.0

// sizeUnitChars is the size term: every 4000 runes add one base unit
// (~1000 tokens of re-produced text).
const sizeUnitChars = 4000.0

// EstimateRecoveryCost returns the page's restoration cost in
// heuristic units:
//
//	cost = base[source] × (1 + runes(text)/4000)
//
// Monotonic in both restore depth and size; stable for identical
// pages (deterministic). Unknown sources fall back to the tool base
// (pessimistic middle).
func EstimateRecoveryCost(p Page) float64 {
	base := sourceBase[p.Source]
	if base == 0 {
		base = sourceBaseFallback
	}
	size := float64(len([]rune(p.Text)))
	return base * (1.0 + size/sizeUnitChars)
}

// WithRecoveryCost fills p.RecoveryCost when it is not set yet —
// first-write-wins: recomputation on re-upsert must not silently
// rewrite history (the cost of an already-materialized page is a
// fact, not an opinion).
func WithRecoveryCost(p Page) Page {
	if p.RecoveryCost > 0 {
		return p
	}
	p.RecoveryCost = EstimateRecoveryCost(p)
	return p
}
