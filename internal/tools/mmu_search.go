package tools

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MMUSearchProvider is the semantic TLB's address translation
// (ADR 0005, card MMU-5.2): query + project → RRF(history BM25,
// memory semantics) → exact mmu pages. The result is the provider's
// own shape (the mmu TranslateResult marshals `supported`, pages and
// notes); a thin adapter at wiring time wraps *mmu.Translator.
// Nil = feature off.
type MMUSearchProvider interface {
	Translate(ctx context.Context, query string, projectID int64) (any, error)
}

// SetMMUSearchProvider installs the translator.
func (r *Registry) SetMMUSearchProvider(p MMUSearchProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mmuSearch = p
}

type MMUSearchIn struct {
	Query     string `json:"query"`
	ProjectID int    `json:"project_id,omitempty"`
}

func handleMMUSearch(r *Registry) mcp.ToolHandlerFor[MMUSearchIn, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in MMUSearchIn) (*mcp.CallToolResult, any, error) {
		r.mu.RLock()
		p := r.mmuSearch
		r.mu.RUnlock()
		if p == nil {
			return nil, notConfigured("mmu"), nil
		}
		if in.Query == "" {
			return nil, nil, fmt.Errorf("query is required (empty search returns everything)")
		}
		out, err := p.Translate(ctx, in.Query, int64(in.ProjectID))
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	}
}
