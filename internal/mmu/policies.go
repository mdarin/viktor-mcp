package mmu

// Card MMU-6.3: the three replacement policies over the MMU-6.2
// harness interface. Which one wins is measured, not presumed.

// GDSPolicy is Greedy-Dual-Size-Frequency (the classic strong
// cost-aware heuristic): H = frequency / recovery_cost + L, the
// lowest H leaves; L ages with each eviction so yesterday's darks
// eventually release their slots. Stateful — the harness drives it
// sequentially.
type GDSPolicy struct {
	L    float64
	seen map[string]float64
}

func (g *GDSPolicy) Name() string { return "gdsf" }

func (g *GDSPolicy) Victim(r []Resident, _ string) string {
	if len(r) == 0 {
		return "" // defensive: no residents, no victim
	}
	if g.seen == nil {
		g.seen = map[string]float64{}
	}
	worst := 0
	worstH := -1.0
	for i := range r {
		// Fading frequency: the harness's Uses counter counts hits
		// since entry; +1 keeps brand-new pages in the game.
		h := (float64(r[i].Uses) + 1.0) / (r[i].Cost + 0.5)
		if prev, ok := g.seen[r[i].Key]; ok && prev > h {
			h = prev // monotone priority: never demote below the recorded H
		}
		h += g.L
		g.seen[r[i].Key] = h - g.L
		if worstH < 0 || h < worstH {
			worstH, worst = h, i
		}
	}
	if worstH > 0 {
		g.L = worstH // Greedy-Dual aging
	}
	return r[worst].Key
}

// PredictorCostPolicy is policy (c): the task-graph predictor's hints
// (MMU-4.2, surfaced as the harness's prefetch markers) protect the
// pages they vouch for — a prefetched-not-yet-requested page is
// predicted demand and leaves last. Among the rest the cost-aware
// scoring decides (stalest-and-cheapest first, MMU-6.2 semantics).
type PredictorCostPolicy struct{}

func (PredictorCostPolicy) Name() string { return "predictor+cost" }

func (PredictorCostPolicy) Victim(r []Resident, _ string) string {
	// Stage 1: only un-predicted pages are evictable.
	pool := make([]int, 0, len(r))
	for i := range r {
		if !r[i].Prefetched {
			pool = append(pool, i)
		}
	}
	if len(pool) == 0 {
		if len(r) == 0 {
			return "" // defensive: no residents, no victim
		}
		// Everything is a prediction now: the oldest hint releases its
		// slot (never hang the simulator).
		oldest := r[0]
		for _, res := range r[1:] {
			if res.LastUsed < oldest.LastUsed {
				oldest = res
			}
		}
		return oldest.Key
	}
	worst := pool[0]
	worstScore := -1.0
	for _, i := range pool {
		rank := float64(r[i].LastUsed + 1)
		score := 1.0 / (rank * (r[i].Cost + 0.5))
		if score > worstScore {
			worstScore, worst = score, i
		}
	}
	return r[worst].Key
}
