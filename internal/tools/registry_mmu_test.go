package tools

import (
	"context"
	"errors"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeSink records page accesses; can be made to fail or panic.
type fakeSink struct {
	records []string
	fail    bool
	panic   bool
}

func (f *fakeSink) RecordPageAccess(_ context.Context, sessionID, pageKey, state, tool string) error {
	if f.panic {
		panic("sink exploded")
	}
	if f.fail {
		return errors.New("sqlite is down")
	}
	f.records = append(f.records, sessionID+"|"+pageKey+"|"+state+"|"+tool)
	return nil
}

func TestSetPageSinkPlumbing(t *testing.T) {
	r := NewRegistry(nil, nil)
	if r.PageSink() != nil {
		t.Fatal("default registry must have no sink (feature off)")
	}
	fs := &fakeSink{}
	r.SetPageSink(fs)
	if r.PageSink() != PageAccessSink(fs) {
		t.Fatal("SetPageSink must install the sink")
	}
}

func TestObservePageAccessBestEffort(t *testing.T) {
	r := NewRegistry(nil, nil)
	ctx := context.Background()

	// No sink: no-op.
	r.observePageAccess(ctx, "ses", "task-44", "requested", "task_get")

	fs := &fakeSink{}
	r.SetPageSink(fs)
	r.observePageAccess(ctx, "ses_1", "task-44", "requested", "task_get")
	if len(fs.records) != 1 || fs.records[0] != "ses_1|task-44|requested|task_get" {
		t.Fatalf("sink record: %v", fs.records)
	}

	// Empty session or page: skipped without touching the sink.
	r.observePageAccess(ctx, "", "task-44", "requested", "task_get")
	r.observePageAccess(ctx, "ses_1", "", "requested", "task_get")
	if len(fs.records) != 1 {
		t.Fatalf("empty ids must not record: %v", fs.records)
	}

	// A failing sink must not error the tool path (degrade pattern).
	fs.fail = true
	r.observePageAccess(ctx, "ses_1", "task-44", "requested", "task_get")

	// A panicking sink must be recovered.
	fs.panic = true
	r.observePageAccess(ctx, "ses_1", "task-44", "requested", "task_get")
}

func TestSessionIDFromContext(t *testing.T) {
	if got := SessionIDFromContext(context.Background()); got != "" {
		t.Fatalf("bare ctx: %q", got)
	}
	ctx := context.WithValue(context.Background(), sessionIDKey, "ses_9")
	if got := SessionIDFromContext(ctx); got != "ses_9" {
		t.Fatalf("ctx session: %q", got)
	}
}

// TestInstrumentSurvivesNilSession pins the invariant that the MMU seam
// never breaks a tool call when no session is attached (CLI probes and
// unit tests pass nil requests).
func TestInstrumentSurvivesNilSession(t *testing.T) {
	r := NewRegistry(nil, nil)
	fs := &fakeSink{}
	r.SetPageSink(fs)
	h := instrument(r, "probe", func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, string, error) {
		return nil, "ok", nil
	})
	_, out, err := h(context.Background(), nil, struct{}{})
	if err != nil || out != "ok" {
		t.Fatalf("instrumented call: %v %v", out, err)
	}
	if len(fs.records) != 0 {
		t.Fatalf("no session → no records: %v", fs.records)
	}
}
