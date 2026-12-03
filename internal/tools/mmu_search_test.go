package tools

import (
	"context"
	"errors"
	"testing"
)

type fakeMMUSearch struct {
	query string
	pid   int64
	calls int
	res   any
	err   error
}

func (f *fakeMMUSearch) Translate(_ context.Context, query string, projectID int64) (any, error) {
	f.calls++
	f.query, f.pid = query, projectID
	if f.err != nil {
		return nil, f.err
	}
	if f.res != nil {
		return f.res, nil
	}
	return map[string]any{
		"supported":  true,
		"query":      query,
		"candidates": []any{},
		"pages":      []any{},
	}, nil
}

func TestSetMMUSearchProviderPlumbing(t *testing.T) {
	r := NewRegistry(nil, nil)
	if r.mmuSearch != nil {
		t.Fatal("default registry must have no translator (feature off)")
	}
	f := &fakeMMUSearch{}
	r.SetMMUSearchProvider(f)
	if r.mmuSearch != MMUSearchProvider(f) {
		t.Fatal("SetMMUSearchProvider must install the provider")
	}
}

func TestMMUSearchHandlerWithProvider(t *testing.T) {
	r := NewRegistry(nil, nil)
	f := &fakeMMUSearch{}
	r.SetMMUSearchProvider(f)
	h := handleMMUSearch(r)
	_, out, err := h(context.Background(), nil, MMUSearchIn{Query: "pipeline", ProjectID: 8})
	if err != nil {
		t.Fatal(err)
	}
	if f.calls != 1 || f.query != "pipeline" || f.pid != 8 {
		t.Fatalf("provider got q=%q pid=%d calls=%d", f.query, f.pid, f.calls)
	}
	m := out.(map[string]any)
	if m["supported"] != true || m["query"] != "pipeline" {
		t.Fatalf("result: %v", m)
	}
}

func TestMMUSearchNotConfiguredAndEmptyQuery(t *testing.T) {
	r := NewRegistry(nil, nil)
	h := handleMMUSearch(r)
	_, out, err := h(context.Background(), nil, MMUSearchIn{Query: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["supported"] != false {
		t.Fatal("no provider must degrade")
	}
	r.SetMMUSearchProvider(&fakeMMUSearch{})
	if _, _, err := h(context.Background(), nil, MMUSearchIn{}); err == nil {
		t.Fatal("empty query must be rejected before the provider")
	}
}

func TestMMUSearchProviderErrorSurfaces(t *testing.T) {
	r := NewRegistry(nil, nil)
	r.SetMMUSearchProvider(&fakeMMUSearch{err: errors.New("pg is down")})
	h := handleMMUSearch(r)
	if _, _, err := h(context.Background(), nil, MMUSearchIn{Query: "x"}); err == nil {
		t.Fatal("provider error must surface")
	}
}
