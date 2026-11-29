package taskdb

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskproc"
)

type Outcome struct {
	Status, Summary, TaskState, Workspace, Branch string
	Candidate                                     *taskflow.Candidate
	NextDecision                                  *taskflow.Decision
	Evidence                                      []taskflow.Evidence
	Delivery                                      *taskflow.Delivery
	Elapsed                                       time.Duration
	// RetryDecision is set only when recovery confirms execution never began.
	RetryDecision bool
}

type Change struct {
	Kind, Text     string
	ExtraTime      time.Duration
	ExtraDecisions int
}

func (s *Store) InFlight(ctx context.Context) (*taskflow.Step, error) {
	return slot(ctx, s.db)
}

func slot(ctx context.Context, q queryer) (*taskflow.Step, error) {
	var b []byte
	err := q.QueryRowContext(ctx, "SELECT record FROM steps JOIN execution_slot ON steps.id=execution_slot.step_id").Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st taskflow.Step
	return &st, json.Unmarshal(b, &st)
}

func (s *Store) Begin(ctx context.Context, taskID, kind string, d *taskflow.Decision) (taskflow.Step, error) {
	id := make([]byte, 16)
	rand.Read(id)
	st := taskflow.Step{ID: hex.EncodeToString(id), TaskID: taskID, Kind: kind, Status: taskflow.Prepared, Decision: d, StartedAt: time.Now()}
	err := s.write(ctx, func(tx *sql.Tx) error {
		existing, err := slot(ctx, tx)
		if err != nil {
			return err
		}
		if existing != nil {
			return ErrSlotOwned
		}
		p, err := load(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if p.Task.State != taskflow.Queued || p.Task.PauseRequested || p.Task.CancelRequested {
			return ErrStopping
		}
		if len(p.Task.PendingNotes) > 0 {
			return ErrPendingReply
		}
		if !reflect.DeepEqual(d, p.Pending) {
			return ErrStaleDecision
		}
		if kind == "lead" {
			p.Task.Decisions++
		}
		if d != nil && kind != "reject_decision" && d.Impact != "" {
			if p.Candidate == nil || p.Candidate.Commit != d.Commit || d.CriteriaVersion != p.Task.CriteriaVersion {
				return ErrStaleDecision
			}
			p.Candidate.Impact, p.Candidate.ImpactReason = d.Impact, d.ImpactReason
			p.Candidate.CriteriaVersion = d.CriteriaVersion
			if d.Impact == "large" || d.Impact == "uncertain" {
				p.Task.RequiredReview = true
			}
		}
		p.Pending = nil
		p.Task.State, p.Task.StateReason = taskflow.Running, ""
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO steps(id,task_id,record) VALUES(?,?,?)", st.ID, st.TaskID, b); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO execution_slot(singleton,step_id) VALUES(1,?)", st.ID); err != nil {
			return err
		}
		return save(ctx, tx, p)
	})
	return st, err
}

func (s *Store) MarkRunning(ctx context.Context, id string, identity taskproc.Identity) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		st, err := requiredSlot(ctx, tx, id)
		if err != nil {
			return err
		}
		if st.Identity != nil {
			if *st.Identity == identity {
				return nil
			}
			return errors.New("step already has a different process identity")
		}
		if identity.StepID != id {
			return errors.New("process identity belongs to a different step")
		}
		p, err := load(ctx, tx, st.TaskID)
		if err != nil {
			return err
		}
		if p.Task.CancelRequested {
			return ErrStopping
		}
		st.Status, st.Identity = taskflow.Running, &identity
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE steps SET record=? WHERE id=?", b, id)
		return err
	})
}

func (s *Store) HoldForRecovery(ctx context.Context, id, reason string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		st, err := requiredSlot(ctx, tx, id)
		if err != nil {
			return err
		}
		p, err := load(ctx, tx, st.TaskID)
		if err != nil {
			return err
		}
		p.Task.State, p.Task.StateReason = taskflow.Blocked, reason
		return save(ctx, tx, p)
	})
}

func requiredSlot(ctx context.Context, tx *sql.Tx, id string) (*taskflow.Step, error) {
	st, err := slot(ctx, tx)
	if err != nil {
		return nil, err
	}
	if st == nil || st.ID != id {
		return nil, ErrSlotOwned
	}
	return st, nil
}

func (s *Store) Finish(ctx context.Context, id string, result Outcome) error {
	encoded, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var previous []byte
		if err := tx.QueryRowContext(ctx, "SELECT outcome FROM steps WHERE id=?", id).Scan(&previous); err != nil {
			return err
		}
		if previous != nil {
			if bytes.Equal(previous, encoded) {
				return nil
			}
			return errors.New("step was already finalized with a different outcome")
		}
		st, err := requiredSlot(ctx, tx, id)
		if err != nil {
			return err
		}
		p, err := load(ctx, tx, st.TaskID)
		if err != nil {
			return err
		}
		if result.Delivery != nil {
			if err := recordDelivery(ctx, tx, st, p, *result.Delivery); err != nil {
				return err
			}
		}
		if result.Workspace != "" {
			p.Task.Worktree, p.Task.Branch = result.Workspace, result.Branch
		}
		if result.Candidate != nil {
			p.Candidate = result.Candidate
		}
		p.Pending = result.NextDecision
		if result.RetryDecision {
			p.Pending = st.Decision
			if st.Kind == "lead" && p.Task.Decisions > 0 {
				p.Task.Decisions--
			}
		}
		for _, e := range result.Evidence {
			if e.ID == "" || e.StepID != id {
				return errors.New("evidence must identify its owning step")
			}
			b, err := json.Marshal(e)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO evidence(id,task_id,record) VALUES(?,?,?)", e.ID, st.TaskID, b); err != nil {
				return err
			}
		}
		p.Task.Remaining = max(0, p.Task.Remaining-max(0, result.Elapsed))
		p.Task.State, p.Task.StateReason = result.TaskState, result.Summary
		if p.Task.State == "" {
			p.Task.State = taskflow.Queued
		}
		switch {
		case p.Task.CancelRequested:
			p.Task.State, p.Task.StateReason = taskflow.Canceled, "canceled after the active step stopped"
			p.Task.CancelRequested, p.Task.PauseRequested = false, false
		case p.Task.PauseRequested:
			p.Task.State, p.Task.StateReason = taskflow.Paused, "paused after the active step"
			p.Task.PauseRequested = false
		case len(p.Task.PendingNotes) > 0:
			p.Task.State = taskflow.Queued
		}
		st.Status, st.Summary, st.NextDecision = result.Status, result.Summary, result.NextDecision
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE steps SET record=?,outcome=? WHERE id=?", b, encoded, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM execution_slot WHERE singleton=1"); err != nil {
			return err
		}
		return save(ctx, tx, p)
	})
}

func recordDelivery(ctx context.Context, tx *sql.Tx, st *taskflow.Step, p projection, d taskflow.Delivery) error {
	if len(p.Task.PendingNotes) > 0 {
		return ErrPendingReply
	}
	if p.Task.PauseRequested || p.Task.CancelRequested {
		return ErrStopping
	}
	if st.Decision == nil || st.Kind != "deliver" || d.CriteriaVersion != p.Task.CriteriaVersion || p.Candidate == nil || d.Commit != p.Candidate.Commit {
		return ErrStaleDecision
	}
	v, err := view(ctx, tx, p.Task.ID)
	if err != nil {
		return err
	}
	evidence, err := taskflow.DeliveryEvidence(v, *st.Decision)
	if err != nil {
		return err
	}
	if !slices.Equal(evidence, d.EvidenceIDs) || d.Branch != p.Task.Branch {
		return errors.New("delivery must record the current branch and verified evidence")
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO deliveries(task_id,record) VALUES(?,?)", p.Task.ID, b)
	return err
}

func (s *Store) Command(ctx context.Context, id string, change Change) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		p, err := load(ctx, tx, id)
		if err != nil {
			return err
		}
		st, err := slot(ctx, tx)
		if err != nil {
			return err
		}
		active := st != nil && st.TaskID == id
		if err := update(&p, change, active); err != nil {
			return err
		}
		return save(ctx, tx, p)
	})
}

func update(p *projection, change Change, active bool) error {
	t := &p.Task
	switch change.Kind {
	case "reply":
		if t.State == taskflow.Canceled || t.CancelRequested {
			return errors.New("task was canceled")
		}
		note := strings.TrimSpace(change.Text)
		if note == "" {
			return errors.New("reply is empty")
		}
		t.PendingNotes = append(t.PendingNotes, note)
		if !active && t.State != taskflow.Paused {
			t.State, t.StateReason = taskflow.Queued, "user input received"
		}
	case "apply_replies":
		if active {
			return ErrSlotOwned
		}
		if len(t.PendingNotes) == 0 {
			return nil
		}
		t.Notes = append(t.Notes, t.PendingNotes...)
		t.PendingNotes = nil
		t.CriteriaVersion++
		if p.Candidate != nil {
			p.Candidate = &taskflow.Candidate{Commit: p.Candidate.Commit, CriteriaVersion: t.CriteriaVersion}
		}
		p.Pending = nil
	case "pause":
		if active {
			t.PauseRequested = true
			return nil
		}
		if t.State == taskflow.Queued || t.State == taskflow.WaitingUser || t.State == taskflow.Blocked {
			t.State, t.StateReason = taskflow.Paused, "paused by user"
		} else if t.State != taskflow.Paused {
			return fmt.Errorf("cannot pause a %s task", t.State)
		}
	case "resume":
		if active {
			return ErrSlotOwned
		}
		if t.State != taskflow.Paused && t.State != taskflow.Blocked {
			return fmt.Errorf("cannot resume a %s task", t.State)
		}
		if change.ExtraTime < 0 || change.ExtraDecisions < 0 || t.Remaining+change.ExtraTime < 0 || t.DecisionLimit+change.ExtraDecisions < 0 {
			return errors.New("invalid budget extension")
		}
		t.Remaining += change.ExtraTime
		t.DecisionLimit += change.ExtraDecisions
		t.State, t.StateReason = taskflow.Queued, "resumed by user"
	case "cancel":
		if active {
			t.CancelRequested = true
			return nil
		}
		if t.State == taskflow.Delivered {
			return errors.New("task has already been delivered")
		}
		t.State, t.StateReason = taskflow.Canceled, "canceled by user"
	case "budget_exhausted":
		if active {
			return ErrSlotOwned
		}
		if len(t.PendingNotes) > 0 {
			return ErrPendingReply
		}
		if t.State == taskflow.Queued {
			t.State, t.StateReason = taskflow.Blocked, change.Text
		}
	default:
		return fmt.Errorf("unknown task command %q", change.Kind)
	}
	return nil
}
