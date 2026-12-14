package fsmstate

import (
	"context"
	"testing"
)

func TestTrajectoryFreezeBaselineRefreshAnchors(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)

	tr, err := s.SetTrajectory(ctx, "inst", 42, "aaa", "/repo", []string{"title", "dod line"})
	if err != nil {
		t.Fatalf("set trajectory: %v", err)
	}
	if tr.BaselineSHA != "aaa" || len(tr.Anchors) != 2 {
		t.Fatalf("first record: %+v", tr)
	}

	// A re-claim refreshes the anchors snapshot but must never move the
	// baseline: the baseline is the start of the work (ADR 0006 §4).
	tr, err = s.SetTrajectory(ctx, "inst", 42, "bbb", "/repo2", []string{"title", "new line", "another"})
	if err != nil {
		t.Fatalf("re-set trajectory: %v", err)
	}
	if tr.BaselineSHA != "aaa" {
		t.Fatalf("baseline moved on re-claim: %q", tr.BaselineSHA)
	}
	if tr.Repo != "/repo" {
		t.Fatalf("repo moved on re-claim: %q", tr.Repo)
	}
	if len(tr.Anchors) != 3 || tr.Anchors[2] != "another" {
		t.Fatalf("anchors not refreshed: %v", tr.Anchors)
	}
	if tr.CreatedAt != tr.UpdatedAt {
		// created_at frozen; updated_at refreshed — they can only differ
		// when the clock ticked, but never the other way around.
		if tr.UpdatedAt < tr.CreatedAt {
			t.Fatalf("updated_at before created_at: %s < %s", tr.UpdatedAt, tr.CreatedAt)
		}
	}

	got, ok, err := s.GetTrajectory(ctx, "inst", 42)
	if err != nil || !ok {
		t.Fatalf("get trajectory: ok=%v err=%v", ok, err)
	}
	if got.BaselineSHA != "aaa" || len(got.Anchors) != 3 {
		t.Fatalf("stored trajectory: %+v", got)
	}
}

func TestTrajectoryAbsentForUnknownTask(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)

	if _, ok, err := s.GetTrajectory(ctx, "inst", 7); err != nil || ok {
		t.Fatalf("unknown task: ok=%v err=%v", ok, err)
	}

	// Isolation: records are per (instance, task_id).
	if _, err := s.SetTrajectory(ctx, "inst", 7, "sha", "", nil); err != nil {
		t.Fatalf("set: %v", err)
	}
	if _, ok, err := s.GetTrajectory(ctx, "other", 7); err != nil || ok {
		t.Fatalf("other instance: ok=%v err=%v", ok, err)
	}
}
