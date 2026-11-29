package taskflow

import (
	"errors"
	"testing"
)

func deliveryFixture() (View, Decision) {
	return View{Task: Task{CriteriaVersion: 2}, Candidate: &Candidate{Commit: "b", CriteriaVersion: 2, Impact: "small", ImpactReason: "one private branch"}, Evidence: []Evidence{
		{ID: "suite", Kind: "suite", Commit: "b", CriteriaVersion: 2, Passed: true, Matched: true},
		{ID: "target", Kind: "target", Commit: "b", CriteriaVersion: 2, Passed: true, Matched: true, Package: "example.org/foo", Test: "TestRegression"},
	}}, Decision{Action: "deliver", Commit: "b", CriteriaVersion: 2, Reason: "regression passed", EvidenceIDs: []string{"target"}}
}

func TestRejectsInvalidActions(t *testing.T) {
	view, _ := deliveryFixture()
	initial := Decision{Action: "code", CriteriaVersion: 2, Reason: "fix", Instruction: "add a check"}
	if err := ValidateDecision(view, initial); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Decision){
		"action":              func(d *Decision) { d.Action = "execute_arbitrary_command" },
		"reason":              func(d *Decision) { d.Reason = " " },
		"stale":               func(d *Decision) { d.CriteriaVersion = 1 },
		"missing instruction": func(d *Decision) { d.Instruction = "" },
		"old impact":          func(d *Decision) { d.Commit = "a"; d.Impact = "large"; d.ImpactReason = "changes a contract" },
		"invalid check": func(d *Decision) {
			d.Action = "check"
			d.Check = &CheckRequest{Kind: "target", Target: "candidate", Package: "./..."}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := initial
			change(&d)
			if err := ValidateDecision(view, d); err == nil {
				t.Fatal("accepted invalid decision")
			}
		})
	}
}

func TestDeliveryRequiresExecutedTargetAndSuite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*View, *Decision)
		want   error
	}{
		{"ready", func(*View, *Decision) {}, nil},
		{"stale suite", func(v *View, _ *Decision) { v.Evidence[0].Commit = "a" }, ErrSuiteNotVerified},
		{"failed suite", func(v *View, _ *Decision) { v.Evidence[0].Passed = false }, ErrSuiteNotVerified},
		{"older criteria target", func(v *View, _ *Decision) { v.Evidence[1].CriteriaVersion = 1 }, ErrTargetNotVerified},
		{"test did not run", func(v *View, _ *Decision) { v.Evidence[1].Matched = false }, ErrTargetNotVerified},
		{"no target cited", func(_ *View, d *Decision) { d.EvidenceIDs = nil }, ErrTargetNotVerified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, d := deliveryFixture()
			tc.change(&v, &d)
			if err := DeliveryReady(v, d); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDeliveryRequiresCurrentIndependentReview(t *testing.T) {
	view, d := deliveryFixture()
	view.Candidate.Impact = ""
	if err := DeliveryReady(view, d); !errors.Is(err, ErrImpactRequired) {
		t.Fatalf("unrated change: %v", err)
	}
	view.Candidate.Impact = "large"
	if err := DeliveryReady(view, d); !errors.Is(err, ErrReviewRequired) {
		t.Fatalf("large change: %v", err)
	}
	view.Task.RequiredReview = true
	view.Candidate.Impact = "small"
	review := Evidence{ID: "review", Kind: "review", Commit: "a", CriteriaVersion: 2, Verdict: "pass"}
	view.Evidence = append(view.Evidence, review)
	if err := DeliveryReady(view, d); !errors.Is(err, ErrReviewRequired) {
		t.Fatalf("new candidate: %v", err)
	}
	view.Evidence[2].Commit = "b"
	if err := DeliveryReady(view, d); err != nil {
		t.Fatalf("current review: %v", err)
	}
	view.Evidence = append(view.Evidence, Evidence{ID: "review2", Kind: "review", Commit: "b", CriteriaVersion: 2, Verdict: "changes_requested"})
	if err := DeliveryReady(view, d); !errors.Is(err, ErrReviewRequired) {
		t.Fatalf("subsequent negative review: %v", err)
	}
}

func TestDeliveryRejectsTargetSupersededByFailure(t *testing.T) {
	v, d := deliveryFixture()
	failure := v.Evidence[1]
	failure.ID = "rerun"
	failure.Passed = false
	failure.ExitCode = 1
	v.Evidence = append(v.Evidence, failure)
	if err := DeliveryReady(v, d); !errors.Is(err, ErrTargetNotVerified) {
		t.Fatalf("superseded test was accepted: %v", err)
	}
}
