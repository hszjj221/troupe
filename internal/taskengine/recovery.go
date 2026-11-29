package taskengine

import (
	"context"
	"fmt"

	"github.com/hszjj221/troupe/internal/taskagent"
	"github.com/hszjj221/troupe/internal/taskcheck"
	"github.com/hszjj221/troupe/internal/taskdb"
	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskgit"
	"github.com/hszjj221/troupe/internal/taskproc"
)

func (e *Engine) Recover(ctx context.Context) error {
	e.execution.Lock()
	defer e.execution.Unlock()
	st, err := e.Store.InFlight(ctx)
	if err != nil || st == nil {
		return err
	}
	v, err := e.Store.View(ctx, st.TaskID)
	if err != nil {
		return err
	}
	var obs taskproc.Observation
	if st.Identity != nil {
		obs, err = taskproc.Observe(*st.Identity)
		if err != nil || obs.Active {
			return e.Store.HoldForRecovery(ctx, st.ID, recoveryReason(obs, err))
		}
	}
	out := e.reconcile(ctx, v, *st, obs)
	out.Elapsed = elapsed(*st, obs)
	if err := e.cleanup(v.Task, *st); err != nil {
		out.Summary += ". Step cleanup: " + err.Error()
	}
	return e.Store.Finish(ctx, st.ID, out)
}

func (e *Engine) reconcile(ctx context.Context, v taskflow.View, st taskflow.Step, obs taskproc.Observation) taskdb.Outcome {
	if !obs.Started && v.Task.CancelRequested {
		return taskdb.Outcome{Status: taskflow.Interrupted, Summary: "task canceled before the previous step launched"}
	}
	if st.Kind == "prepare_workspace" {
		return e.prepare(ctx, v)
	}
	if !obs.Started {
		return taskdb.Outcome{Status: taskflow.Interrupted, Summary: "previous step never launched; it can be scheduled again", RetryDecision: true}
	}
	w := workspace(v.Task)
	if st.Kind == "code" {
		commit, found, err := taskgit.FrozenCommit(ctx, w, st.ID)
		if err != nil {
			return failure(err, true)
		}
		if found {
			out := outcome("recovered a previously frozen candidate")
			if commit != v.Task.Base && (v.Candidate == nil || v.Candidate.Commit != commit) {
				out.Candidate = &taskflow.Candidate{Commit: commit, CriteriaVersion: v.Task.CriteriaVersion}
			}
			return out
		}
		if obs.Result != nil {
			result, err := taskagent.ReadCode(v.Task.Policy.Coder, *obs.Result)
			if err == nil {
				return freeze(ctx, w, v, st, result.Summary)
			}
		}
		out := freeze(ctx, w, v, st, "previous Coder exit was unconfirmed; retained checkout changes for Leader inspection")
		if out.Status == taskflow.Succeeded {
			out.Status = taskflow.Interrupted
		}
		return out
	}
	out := taskdb.Outcome{Status: taskflow.Interrupted, Summary: "previous step stopped without a verified result"}
	if obs.Result == nil {
		return out
	}
	result := *obs.Result
	switch st.Kind {
	case "lead":
		d, err := taskagent.ReadDecision(v.Task.Policy.Leader, result)
		if err != nil {
			out.Summary = fmt.Sprintf("previous Leader output could not be recovered: %v", err)
			return out
		}
		out = outcome(d.Reason)
		out.NextDecision = &d
	case "check":
		ev, err := taskcheck.ReadResult(checkInput(v, st, e.paths(st)), result)
		if err != nil {
			out.Summary = fmt.Sprintf("previous check output could not be recovered: %v", err)
			return out
		}
		out = checked(ev)
	case "review":
		r, err := taskagent.ReadReview(v.Task.Policy.Reviewer, result)
		if err != nil {
			out.Summary = fmt.Sprintf("previous review output could not be recovered: %v", err)
			return out
		}
		out = reviewed(v, st, r, result.Stdout)
	}
	return out
}
