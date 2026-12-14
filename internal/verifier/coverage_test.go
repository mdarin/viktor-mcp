package verifier

import "testing"

func TestAnchorCoverage(t *testing.T) {
	anchors := []string{
		"trajectory: baseline эпика + target-якоря цели",
		"хранение baseline+якорей в fsmstate-record",
		"полностью посторонний якорь без следов в коде",
	}
	diff := "feat(trajectory): store baseline and anchors in fsmstate-record (SQLite)\n\n+func (s *Store) SetTrajectory(...)"

	covered, missed := AnchorCoverage(anchors, diff)
	if len(covered) != 2 {
		t.Fatalf("covered = %v, want 2 anchors", covered)
	}
	if len(missed) != 1 || missed[0] != anchors[2] {
		t.Fatalf("missed = %v, want only %q", missed, anchors[2])
	}

	// Empty diff: nothing is covered.
	covered, missed = AnchorCoverage(anchors, "")
	if len(covered) != 0 || len(missed) != 3 {
		t.Fatalf("empty diff coverage: covered=%v missed=%v", covered, missed)
	}

	// An anchor without extractable keywords is covered only by its
	// full text appearing in the diff.
	short := []string{"do it"}
	covered, _ = AnchorCoverage(short, "please DO IT now")
	if len(covered) != 1 {
		t.Fatalf("keyword-less anchor full-text match: covered=%v", covered)
	}
	covered, _ = AnchorCoverage(short, "please do them now")
	if len(covered) != 0 {
		t.Fatalf("keyword-less anchor absent text must not count: covered=%v", covered)
	}
}
