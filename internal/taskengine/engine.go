// Package taskengine advances and recovers a single owned task step.
package taskengine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/hszjj221/troupe/internal/taskagent"
	"github.com/hszjj221/troupe/internal/taskdb"
	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskproc"
)

type Dependencies struct {
	Store     *taskdb.Store
	Roles     taskagent.Roles
	StateRoot string
}

type Engine struct {
	Dependencies
	execution sync.Mutex
	activeMu  sync.Mutex
	active    *activeStep
}

type activeStep struct {
	taskID string
	cancel context.CancelFunc
	done   chan struct{}
}

func New(deps Dependencies) *Engine { return &Engine{Dependencies: deps} }

func (e *Engine) Advance(ctx context.Context, id string) error {
	e.execution.Lock()
	defer e.execution.Unlock()
	view, err := e.Store.View(ctx, id)
	if err != nil || view.Task.State != taskflow.Queued {
		return err
	}
	if len(view.Task.PendingNotes) > 0 {
		return e.Store.Command(ctx, id, taskdb.Change{Kind: "apply_replies"})
	}
	t := view.Task
	d := view.PendingDecision
	if t.Remaining <= 0 || (d == nil && t.Decisions >= t.DecisionLimit) {
		reason := "execution time budget exhausted"
		if t.Remaining > 0 {
			reason = "Leader decision budget exhausted"
		}
		return retryable(e.Store.Command(ctx, id, taskdb.Change{Kind: "budget_exhausted", Text: reason}))
	}
	kind := "lead"
	var rejected error
	switch {
	case t.Worktree == "":
		kind = "prepare_workspace"
	case d != nil:
		kind = d.Action
		rejected = taskflow.ValidateDecision(view, *d)
		if rejected == nil && kind == "deliver" {
			rejected = taskflow.DeliveryReady(view, *d)
		}
		if rejected != nil {
			kind = "reject_decision"
		}
	}

	step, err := e.Store.Begin(ctx, id, kind, d)
	if err != nil {
		return retryable(err)
	}
	stepCtx, cancel := context.WithTimeout(ctx, t.Remaining)
	active := &activeStep{taskID: id, cancel: cancel, done: make(chan struct{})}
	e.activeMu.Lock()
	e.active = active
	e.activeMu.Unlock()
	defer func() {
		cancel()
		e.activeMu.Lock()
		e.active = nil
		close(active.done)
		e.activeMu.Unlock()
	}()
	latest, err := e.Store.View(stepCtx, id)
	if err != nil {
		return err
	}
	if latest.Task.CancelRequested {
		cancel()
	}

	out := taskdb.Outcome{Status: taskflow.Interrupted, Summary: "step canceled before execution"}
	var identity *taskproc.Identity
	if stepCtx.Err() == nil {
		if rejected != nil {
			out = taskdb.Outcome{Status: taskflow.Failed, Summary: rejected.Error()}
		} else {
			out = e.run(stepCtx, view, step, func(id taskproc.Identity) error {
				if err := e.Store.MarkRunning(stepCtx, step.ID, id); err != nil {
					return err
				}
				identity = &id
				return nil
			})
		}
	}
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer finishCancel()
	if identity != nil {
		observation, err := taskproc.Observe(*identity)
		if err != nil || observation.Active {
			return e.Store.HoldForRecovery(finishCtx, step.ID, recoveryReason(observation, err))
		}
	}
	// The command is settled, but a daemon shutdown must leave the intent
	// available for restart to recover its output and any partial writes.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.cleanup(view.Task, step); err != nil {
		out.Summary += ". Step cleanup: " + err.Error()
	}

	if err := stepCtx.Err(); err != nil && out.Delivery == nil {
		out.Status = taskflow.Interrupted
		if errors.Is(err, context.DeadlineExceeded) {
			out.TaskState, out.Summary = taskflow.Blocked, "execution time budget exhausted"
		}
	}
	out.Elapsed = time.Since(step.StartedAt)
	err = e.Store.Finish(finishCtx, step.ID, out)
	if out.Delivery != nil && (errors.Is(err, taskdb.ErrPendingReply) || errors.Is(err, taskdb.ErrStopping)) {
		return e.Store.Finish(finishCtx, step.ID, taskdb.Outcome{Status: taskflow.Interrupted, Summary: err.Error(), Elapsed: out.Elapsed})
	}
	return err
}

func retryable(err error) error {
	if errors.Is(err, taskdb.ErrPendingReply) || errors.Is(err, taskdb.ErrStopping) || errors.Is(err, taskdb.ErrStaleDecision) {
		return nil
	}
	return err
}

// Cancel persists the intent before interrupting a running command.
func (e *Engine) Cancel(ctx context.Context, id string) error {
	if err := e.Store.Command(ctx, id, taskdb.Change{Kind: "cancel"}); err != nil {
		return err
	}
	e.activeMu.Lock()
	active := e.active
	if active != nil && active.taskID == id {
		active.cancel()
	}
	e.activeMu.Unlock()
	if active == nil || active.taskID != id {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-active.done:
		return nil
	}
}

func recoveryReason(observation taskproc.Observation, err error) string {
	if err != nil {
		return fmt.Sprintf("cannot confirm previous step stopped: %v", err)
	}
	if observation.Active {
		return "waiting for the previous step process group to exit"
	}
	return "previous step needs recovery"
}
