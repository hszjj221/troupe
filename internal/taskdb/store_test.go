package taskdb

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskproc"
)

func fixture(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, id := range []string{"a", "b"} {
		if err := s.Create(t.Context(), taskflow.Task{ID: id, Goal: "fix", Base: "base", CriteriaVersion: 1, DecisionLimit: 12, Remaining: time.Minute}); err != nil {
			t.Fatal(err)
		}
	}
	return s, path
}

func begin(t *testing.T, s *Store, id, kind string, d *taskflow.Decision) taskflow.Step {
	t.Helper()
	step, err := s.Begin(t.Context(), id, kind, d)
	if err != nil {
		t.Fatal(err)
	}
	return step
}

func finish(t *testing.T, s *Store, step taskflow.Step, result Outcome) {
	t.Helper()
	if err := s.Finish(t.Context(), step.ID, result); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyOneStepCanBeOwned(t *testing.T) {
	s, _ := fixture(t)
	d := taskflow.Decision{Action: "code", Reason: "fix", Instruction: "code", CriteriaVersion: 1}
	lead := begin(t, s, "a", "lead", nil)
	finish(t, s, lead, Outcome{Status: taskflow.Succeeded, NextDecision: &d})
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, id := range []string{"a", "b"} {
		wg.Go(func() {
			kind := "lead"
			var decision *taskflow.Decision
			if id == "a" {
				kind = "code"
				decision = &d
			}
			_, err := s.Begin(t.Context(), id, kind, decision)
			results <- err
		})
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrSlotOwned) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful claims: %d", successes)
	}
	step, err := s.InFlight(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if step.TaskID != "a" {
		finish(t, s, *step, Outcome{Status: taskflow.Succeeded})
		begin(t, s, "a", "code", &d)
	}
	v, err := s.View(t.Context(), "a")
	if err != nil || v.PendingDecision != nil {
		t.Fatalf("pending decision not consumed: %+v %v", v, err)
	}
}

func TestReopenKeepsIntentAndEvidence(t *testing.T) {
	s, path := fixture(t)
	step := begin(t, s, "a", "prepare_workspace", nil)
	ev := taskflow.Evidence{ID: "previous", StepID: step.ID, Kind: "target", Commit: "one"}
	finish(t, s, step, Outcome{Status: taskflow.Succeeded, Evidence: []taskflow.Evidence{ev}})
	lead := begin(t, s, "a", "lead", nil)
	identity := taskproc.Identity{StepID: lead.ID, ProcessGroup: 333, JournalDir: "/hold"}
	if err := s.MarkRunning(t.Context(), lead.ID, identity); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.HoldForRecovery(t.Context(), lead.ID, "writer active"); err != nil {
		t.Fatal(err)
	}
	v, err := s.View(t.Context(), "a")
	if err != nil || v.Task.State != taskflow.Blocked || len(v.Evidence) != 1 {
		t.Fatalf("view: %+v %v", v, err)
	}
	got, err := s.InFlight(t.Context())
	if err != nil || got.ID != lead.ID || got.Identity == nil || *got.Identity != identity {
		t.Fatalf("in flight: %+v %v", got, err)
	}
}

func TestPendingReplyBlocksDelivery(t *testing.T) {
	s, _ := fixture(t)
	d := taskflow.Decision{Action: "deliver", Commit: "candidate", Reason: "fixed", CriteriaVersion: 1}
	lead := begin(t, s, "a", "lead", nil)
	finish(t, s, lead, Outcome{Status: taskflow.Succeeded, Candidate: &taskflow.Candidate{Commit: "candidate", CriteriaVersion: 1}, NextDecision: &d})
	step := begin(t, s, "a", "deliver", &d)
	if err := s.Command(t.Context(), "a", Change{Kind: "reply", Text: "one more case"}); err != nil {
		t.Fatal(err)
	}
	out := Outcome{Status: taskflow.Succeeded, Delivery: &taskflow.Delivery{Commit: d.Commit, CriteriaVersion: 1}}
	if err := s.Finish(t.Context(), step.ID, out); !errors.Is(err, ErrPendingReply) {
		t.Fatalf("delivery: %v", err)
	}
	finish(t, s, step, Outcome{Status: taskflow.Interrupted})
	if err := s.Command(t.Context(), "a", Change{Kind: "apply_replies"}); err != nil {
		t.Fatal(err)
	}
	v, err := s.View(t.Context(), "a")
	if err != nil || v.Task.CriteriaVersion != 2 || v.Candidate.Commit != "candidate" || len(v.Deliveries) != 0 {
		t.Fatalf("view: %+v %v", v, err)
	}
}

func TestWaitingTaskReleasesSlot(t *testing.T) {
	s, _ := fixture(t)
	step := begin(t, s, "a", "lead", nil)
	finish(t, s, step, Outcome{Status: taskflow.Succeeded, TaskState: taskflow.WaitingUser, Summary: "which case?"})
	next, err := s.Next(t.Context())
	if err != nil || next.Task.ID != "b" {
		t.Fatalf("next: %+v %v", next, err)
	}
	v, err := s.View(t.Context(), "a")
	if err != nil || v.Task.StateReason != "which case?" {
		t.Fatalf("waiting: %+v %v", v, err)
	}
}

func TestRejectedDeliveryPinsIndependentReview(t *testing.T) {
	s, _ := fixture(t)
	d := taskflow.Decision{Action: "deliver", Commit: "candidate", Reason: "verify first", CriteriaVersion: 1, Impact: "large", ImpactReason: "changes exported behavior"}
	lead := begin(t, s, "a", "lead", nil)
	finish(t, s, lead, Outcome{Status: taskflow.Succeeded, Candidate: &taskflow.Candidate{Commit: "candidate", CriteriaVersion: 1}, NextDecision: &d})
	reject := begin(t, s, "a", "reject_decision", &d)
	finish(t, s, reject, Outcome{Status: taskflow.Failed, Summary: "an independent review is missing"})
	v, err := s.View(t.Context(), "a")
	if err != nil || !v.Task.RequiredReview || v.Candidate == nil || v.Candidate.Impact != "large" {
		t.Fatalf("review requirement lost: %+v %v", v, err)
	}
}
