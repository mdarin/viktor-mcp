package mmu

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
)

// Card MMU-6.2: the trajectory harness — a reproducible simulator
// that runs any eviction policy over realistic agent access streams
// and reports hit rate, average miss cost and prefetch usefulness.
// Without such a corpus, comparing policies is hand-waving; with
// fixed seeds it is arithmetic.

// AccessKind distinguishes real requests from prefetch hints.
type AccessKind int

const (
	// AccessRequest is the agent asking for a page (a miss here is a
	// fault — the expensive kind).
	AccessRequest AccessKind = iota
	// AccessPrefetch is a policy hint: the page enters the cache
	// before it is requested (never a miss, but costs a slot).
	AccessPrefetch
)

// Access is one step of an agent trajectory.
type Access struct {
	Step int
	Key  string
	Kind AccessKind
}

// Trajectory is a full access stream with its generator seed (the
// reproducibility anchor).
type Trajectory struct {
	Name     string
	Seed     int64
	Capacity int
	Accesses []Access
}

// PageMeta is the corpus metadata the policies may price with.
type PageMeta struct {
	Key  string
	Cost float64 // recovery cost, card MMU-6.1 units
}

// Resident is one cached page as the policy sees it.
type Resident struct {
	Key      string
	Cost     float64
	LastUsed int // step of the last request
	Uses     int
	// Prefetched marks pages that entered via a hint and have not
	// been requested since.
	Prefetched bool
}

// EvictionPolicy is the online policy under test: given the resident
// set and the incoming key, name the victim.
type EvictionPolicy interface {
	Name() string
	Victim(resident []Resident, incoming string) string
}

// LRUPolicy evicts the least recently requested page.
type LRUPolicy struct{}

func (LRUPolicy) Name() string { return "lru" }

func (LRUPolicy) Victim(r []Resident, _ string) string {
	if len(r) == 0 {
		return "" // defensive: no residents, no victim
	}
	worst := 0
	for i := range r {
		if r[i].LastUsed < r[worst].LastUsed {
			worst = i
		}
	}
	return r[worst].Key
}

// CostAwarePolicy is the mmu design policy: evict stale AND cheap
// first — the minimal (recency_rank × recovery_cost) product leaves,
// so both old and cheap push a page toward the door (MMU-1.2's
// "холодные и дешёвые уходят первыми"). Prefetched pages age faster:
// an unused hint should release its slot sooner.
type CostAwarePolicy struct{}

func (CostAwarePolicy) Name() string { return "cost-aware" }

func (CostAwarePolicy) Victim(r []Resident, _ string) string {
	if len(r) == 0 {
		return "" // defensive: no residents, no victim
	}
	worst := 0
	worstScore := -1.0
	for i := range r {
		rank := float64(r[i].LastUsed + 1) // 1 = oldest step seen so far
		if r[i].Prefetched {
			rank /= 2 // unused hints release their slots sooner
		}
		score := 1.0 / (rank * (r[i].Cost + 0.5))
		if score > worstScore {
			worstScore, worst = score, i
		}
	}
	return r[worst].Key
}

// HarnessReport is one policy's numbers over one trajectory.
type HarnessReport struct {
	Policy     string  `json:"policy"`
	Trajectory string  `json:"trajectory"`
	Seed       int64   `json:"seed"`
	Requests   int     `json:"requests"`
	Hits       int     `json:"hits"`
	Misses     int     `json:"misses"`
	HitRate    float64 `json:"hit_rate"`
	// AvgMissCost is the mean recovery cost of the pages that missed —
	// a hit-rate drop hurts more when the misses are expensive.
	AvgMissCost float64 `json:"avg_miss_cost"`
	// PrefetchTotal/PrefetchUseful: a hint is useful when the page is
	// really requested before its slot is evicted.
	PrefetchTotal   int     `json:"prefetch_total"`
	PrefetchUseful  int     `json:"prefetch_useful"`
	PrefetchUseRate float64 `json:"prefetch_use_rate"`
}

// String renders the report row for the artifact.
func (r HarnessReport) String() string {
	return fmt.Sprintf("%-12s %s seed=%d hit_rate=%.3f avg_miss_cost=%.1f prefetch_use=%.2f (%d/%d)",
		r.Policy, r.Trajectory, r.Seed, r.HitRate, r.AvgMissCost, r.PrefetchUseRate,
		r.PrefetchUseful, r.PrefetchTotal)
}

// Simulate runs the trajectory against the policy with the given
// cache capacity. Deterministic: no clocks, no randomness, no map
// iteration order in decisions.
func Simulate(tr Trajectory, policy EvictionPolicy, corpus []PageMeta) HarnessReport {
	cost := make(map[string]float64, len(corpus))
	for _, m := range corpus {
		cost[m.Key] = m.Cost
	}
	rep := HarnessReport{Policy: policy.Name(), Trajectory: tr.Name, Seed: tr.Seed}
	resident := make([]Resident, 0, tr.Capacity)
	has := func(key string) (int, bool) {
		for i := range resident {
			if resident[i].Key == key {
				return i, true
			}
		}
		return -1, false
	}
	for _, a := range tr.Accesses {
		idx, ok := has(a.Key)
		if a.Kind == AccessPrefetch {
			rep.PrefetchTotal++
			if ok {
				continue // already warm
			}
			if len(resident) >= tr.Capacity {
				victim := policy.Victim(resident, a.Key)
				for i := range resident {
					if resident[i].Key == victim {
						resident = append(resident[:i], resident[i+1:]...)
						break
					}
				}
			}
			resident = append(resident, Resident{
				Key: a.Key, Cost: cost[a.Key], LastUsed: a.Step, Prefetched: true,
			})
			continue
		}
		rep.Requests++
		if ok {
			rep.Hits++
			resident[idx].LastUsed = a.Step
			resident[idx].Uses++
			if resident[idx].Prefetched {
				// The hint paid off: requested before eviction.
				rep.PrefetchUseful++
				resident[idx].Prefetched = false
			}
			continue
		}
		rep.Misses++
		rep.AvgMissCost += cost[a.Key]
		if len(resident) >= tr.Capacity {
			victim := policy.Victim(resident, a.Key)
			for i := range resident {
				if resident[i].Key == victim {
					resident = append(resident[:i], resident[i+1:]...)
					break
				}
			}
		}
		resident = append(resident, Resident{
			Key: a.Key, Cost: cost[a.Key], LastUsed: a.Step, Uses: 1,
		})
	}
	if rep.Requests > 0 {
		rep.HitRate = float64(rep.Hits) / float64(rep.Requests)
	}
	if rep.Misses > 0 {
		rep.AvgMissCost /= float64(rep.Misses)
	}
	if rep.PrefetchTotal > 0 {
		rep.PrefetchUseRate = float64(rep.PrefetchUseful) / float64(rep.PrefetchTotal)
	}
	return rep
}

// GenerateTrajectory builds a realistic agent access stream from a
// fixed seed (the reproducibility AC). The script mixes four
// behaviours: work bursts on a small working set (temporal locality),
// switches to a fresh set, returns to an earlier one (revisits), and
// one-off probes (guaranteed misses).
func GenerateTrajectory(name string, seed int64, keys []string, capacity, steps int) Trajectory {
	rng := rand.New(rand.NewSource(seed)) // #nosec G404 — the seed IS the feature: reproducibility, not secrecy
	tr := Trajectory{Name: name, Seed: seed, Capacity: capacity}
	push := func(key string, kind AccessKind) {
		tr.Accesses = append(tr.Accesses, Access{Step: len(tr.Accesses), Key: key, Kind: kind})
	}
	if len(keys) < 8 {
		panic("harness: need at least 8 corpus keys")
	}
	workingSet := keys[:4]
	prevSets := [][]string{}
	prefetchBudget := steps / 12

	for s := 0; s < steps; s++ {
		switch roll := rng.Intn(100); {
		case roll < 55:
			// Work burst: hot loop over the current set, skewed.
			k := workingSet[rng.Intn(len(workingSet))]
			push(k, AccessRequest)
		case roll < 70:
			// Switch: park the current set, adopt a new one; the
			// first pages of the new set arrive with prefetch hints.
			prevSets = append(prevSets, workingSet)
			start := 4 + rng.Intn(len(keys)-4)
			end := start + 3
			if end > len(keys) {
				end = len(keys)
			}
			workingSet = keys[start:end]
			if prefetchBudget > 0 {
				push(workingSet[0], AccessPrefetch)
				prefetchBudget--
			}
			push(workingSet[0], AccessRequest)
		case roll < 85 && len(prevSets) > 0:
			// Return: revisit a parked set — temporal locality at
			// distance; only pages still make sense to request.
			old := prevSets[rng.Intn(len(prevSets))]
			workingSet = old
			push(old[rng.Intn(len(old))], AccessRequest)
		default:
			// One-off probe of a rarely-touched page.
			push(keys[rng.Intn(len(keys))], AccessRequest)
		}
	}
	return tr
}

// GenerateLaggedTrajectory is the prediction-friendly variant
// (MMU-6.4): prefetch hints for a new working set land `lag` steps
// BEFORE the first real request to it — the window in which a
// prediction must survive eviction to pay off. Policies that protect
// predicted demand differ from plain cost-awareness exactly here;
// the instant-hint generator cannot tell them apart.
func GenerateLaggedTrajectory(name string, seed int64, keys []string, capacity, steps, lag int) Trajectory {
	if lag < 1 {
		panic("harness: lag must be positive")
	}
	rng := rand.New(rand.NewSource(seed)) // #nosec G404 — the seed IS the feature: reproducibility, not secrecy
	tr := Trajectory{Name: name, Seed: seed, Capacity: capacity}
	push := func(key string, kind AccessKind) {
		tr.Accesses = append(tr.Accesses, Access{Step: len(tr.Accesses), Key: key, Kind: kind})
	}
	if len(keys) < 8 {
		panic("harness: need at least 8 corpus keys")
	}
	current := keys[:4]
	for s := 0; s < steps; {
		// Switch: predict the new set, keep working on the old one
		// for lag steps, then burst on the prediction.
		prev := current
		start := 4 + rng.Intn(len(keys)-4)
		end := start + 4
		if end > len(keys) {
			end = len(keys)
		}
		next := keys[start:end]
		for _, k := range next {
			push(k, AccessPrefetch)
		}
		for d := 0; d < lag && s < steps; d++ {
			push(prev[rng.Intn(len(prev))], AccessRequest)
			s++
		}
		for b := 0; b < 10 && s < steps; b++ {
			push(next[rng.Intn(len(next))], AccessRequest)
			s++
		}
		current = next
	}
	return tr
}

// FormatReports renders the artifact table (sorted for stable docs).
func FormatReports(reps []HarnessReport) string {
	sorted := append([]HarnessReport(nil), reps...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Trajectory != sorted[j].Trajectory {
			return sorted[i].Trajectory < sorted[j].Trajectory
		}
		return sorted[i].Policy < sorted[j].Policy
	})
	var b strings.Builder
	b.WriteString("| trajectory | seed | policy | hit_rate | avg_miss_cost | prefetch_use |\n")
	b.WriteString("|---|---|---|---|---|---|\n")
	for _, r := range sorted {
		fmt.Fprintf(&b, "| %s | %d | %s | %.3f | %.1f | %.2f (%d/%d) |\n",
			r.Trajectory, r.Seed, r.Policy, r.HitRate, r.AvgMissCost,
			r.PrefetchUseRate, r.PrefetchUseful, r.PrefetchTotal)
	}
	return b.String()
}
