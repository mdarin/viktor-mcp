package tools

import (
	"context"
	"errors"
	"testing"
)

type fakeMMUStatus struct {
	session string
	k       int
	calls   int
}

func (f *fakeMMUStatus) StatusReport(_ context.Context, sessionID string, k int) (map[string]any, error) {
	f.calls++
	f.session, f.k = sessionID, k
	return map[string]any{
		"supported":             true,
		"session_id":            sessionID,
		"working_set_size":      int64(3),
		"faults":                int64(1),
		"prefetch_total":        3,
		"prefetch_useful":       1,
		"hit_rate_contribution": 0.5,
	}, nil
}

func TestSetMMUStatusProviderPlumbing(t *testing.T) {
	r := NewRegistry(nil, nil)
	if r.mmuStatus != nil {
		t.Fatal("default registry must have no status provider (feature off)")
	}
	f := &fakeMMUStatus{}
	r.SetMMUStatusProvider(f)
	if r.mmuStatus != MMUStatusProvider(f) {
		t.Fatal("SetMMUStatusProvider must install the provider")
	}
}

func TestMMUStatusHandlerWithProvider(t *testing.T) {
	r := NewRegistry(nil, nil)
	f := &fakeMMUStatus{}
	r.SetMMUStatusProvider(f)
	h := handleMMUStatus(r)
	ctx := context.WithValue(context.Background(), sessionIDKey, "ses_9")
	_, out, err := h(ctx, nil, MMUStatusIn{K: 7})
	if err != nil {
		t.Fatal(err)
	}
	if f.calls != 1 || f.session != "ses_9" || f.k != 7 {
		t.Fatalf("provider got session=%q k=%d calls=%d", f.session, f.k, f.calls)
	}
	m := out.(map[string]any)
	if m["prefetch_useful"] != 1 || m["supported"] != true {
		t.Fatalf("status: %v", m)
	}
}

func TestMMUStatusNotConfigured(t *testing.T) {
	r := NewRegistry(nil, nil)
	h := handleMMUStatus(r)
	_, out, err := h(context.Background(), nil, MMUStatusIn{})
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["supported"] != false {
		t.Fatalf("no provider must degrade: %v", m)
	}
}

type brokenMMUStatus struct{}

func (brokenMMUStatus) StatusReport(context.Context, string, int) (map[string]any, error) {
	return nil, errors.New("registry closed")
}

func TestMMUStatusProviderErrorSurfaces(t *testing.T) {
	r := NewRegistry(nil, nil)
	r.SetMMUStatusProvider(brokenMMUStatus{})
	h := handleMMUStatus(r)
	if _, _, err := h(context.Background(), nil, MMUStatusIn{}); err == nil {
		t.Fatal("provider error must surface, not vanish")
	}
}
