package fsmstate

import (
	"context"
	"testing"
)

func TestTrajectoryStepsAppendOnly(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)

	if _, ok, err := s.LastStep(ctx, "inst", 42); err != nil || ok {
		t.Fatalf("no steps yet: ok=%v err=%v", ok, err)
	}

	if _, err := s.RecordStep(ctx, "inst", 42, 43, "sha-1"); err != nil {
		t.Fatalf("record step 1: %v", err)
	}
	if _, err := s.RecordStep(ctx, "inst", 42, 44, "sha-2"); err != nil {
		t.Fatalf("record step 2: %v", err)
	}

	last, ok, err := s.LastStep(ctx, "inst", 42)
	if err != nil || !ok {
		t.Fatalf("last step: ok=%v err=%v", ok, err)
	}
	if last.TaskID != 44 || last.SHA != "sha-2" {
		t.Fatalf("last step = %+v, want task 44 at sha-2", last)
	}

	// Isolation per (instance, epic).
	if _, ok, err := s.LastStep(ctx, "other", 42); err != nil || ok {
		t.Fatalf("other instance: ok=%v err=%v", ok, err)
	}
}
