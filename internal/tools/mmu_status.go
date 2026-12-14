package tools

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MMUStatusProvider supplies the semantic MMU status report
// (ADR 0005, card MMU-4.3). Satisfied by *mmu.PageRegistry; the
// structural interface keeps wiring loose. Nil = feature off.
type MMUStatusProvider interface {
	StatusReport(ctx context.Context, sessionID string, k int) (map[string]any, error)
}

// SetMMUStatusProvider installs the status provider (session field of
// Registry).
func (r *Registry) SetMMUStatusProvider(p MMUStatusProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mmuStatus = p
}

type MMUStatusIn struct {
	// K is the "requested within k steps" window; 0 = mmu default.
	K int `json:"k,omitempty"`
}

func handleMMUStatus(r *Registry) mcp.ToolHandlerFor[MMUStatusIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in MMUStatusIn) (*mcp.CallToolResult, any, error) {
		r.mu.RLock()
		p := r.mmuStatus
		r.mu.RUnlock()
		if p == nil {
			return nil, notConfigured("mmu"), nil
		}
		sessionID := SessionIDFromContext(ctx)
		out, err := p.StatusReport(ctx, sessionID, in.K)
		if err != nil {
			return nil, nil, err
		}
		// Trajectory drift counters (card #1699): how many drift events
		// were journaled and how many were deduped into existing
		// entries — the honest-usefulness data for the operator.
		out["trajectory"] = map[string]any{
			"drifts_recorded": r.trajDrifts.Load(),
			"drifts_deduped":  r.trajDeduped.Load(),
			"drifts_hinted":   r.trajHinted.Load(),
		}
		return nil, out, nil
	}
}
