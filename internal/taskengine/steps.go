package taskengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/hszjj221/troupe/internal/taskagent"
	"github.com/hszjj221/troupe/internal/taskcheck"
	"github.com/hszjj221/troupe/internal/taskdb"
	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskgit"
	"github.com/hszjj221/troupe/internal/taskproc"
)

type stepPaths struct{ scratch, journal, checkout string }

func (e *Engine) paths(st taskflow.Step) stepPaths {
	root := filepath.Join(e.StateRoot, "steps", st.ID)
	return stepPaths{filepath.Join(root, "scratch"), filepath.Join(root, "journal"), filepath.Join(root, "checkout")}
}

func workspace(t taskflow.Task) taskgit.Workspace {
	return taskgit.Workspace{Repo: taskgit.Repo{Root: t.Repo, Head: t.Base}, Path: t.Worktree, Branch: t.Branch}
}

func outcome(summary string) taskdb.Outcome {
	return taskdb.Outcome{Status: taskflow.Succeeded, Summary: summary}
}

func failure(err error, blocked bool) taskdb.Outcome {
	out := taskdb.Outcome{Status: taskflow.Failed, Summary: err.Error()}
	if blocked {
		out.TaskState = taskflow.Blocked
	}
	return out
}

func (e *Engine) prepare(ctx context.Context, v taskflow.View) taskdb.Outcome {
	w, err := taskgit.Prepare(ctx, workspace(v.Task).Repo, v.Task.ID, e.StateRoot)
	if err != nil {
		return failure(err, true)
	}
	out := outcome("prepared the task worktree at " + v.Task.Base)
	out.Workspace, out.Branch = w.Path, w.Branch
	return out
}

func (e *Engine) run(ctx context.Context, v taskflow.View, st taskflow.Step, onPrepared func(taskproc.Identity) error) taskdb.Outcome {
	w := workspace(v.Task)
	switch st.Kind {
	case "prepare_workspace":
		return e.prepare(ctx, v)
	case "ask":
		out := outcome(st.Decision.Instruction)
		out.TaskState = taskflow.WaitingUser
		return out
	case "block":
		out := outcome(st.Decision.Reason)
		out.TaskState = taskflow.Blocked
		return out
	case "deliver":
		out := e.deliver(ctx, v, st)
		return out
	}
	paths := e.paths(st)
	for _, path := range []string{paths.journal, paths.scratch} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return failure(err, true)
		}
	}
	request := taskagent.Request{View: v, StepID: st.ID, Dir: w.Path, JournalDir: paths.journal, Scratch: paths.scratch, OnPrepared: onPrepared}
	if st.Decision != nil {
		request.Instruction = st.Decision.Instruction
	}
	switch st.Kind {
	case "lead":
		decision, err := e.Roles.Lead(ctx, request)
		if err != nil {
			return failure(err, true)
		}
		out := outcome(decision.Reason)
		out.NextDecision = &decision
		return out
	case "code":
		result, err := e.Roles.Code(ctx, request)
		if err != nil {
			// The result may be invalid while the process is still being settled.
			// A later Leader can see and freeze the preserved edits through a new code step.
			out := failure(err, errors.Is(err, taskproc.ErrIsolationUnavailable))
			out.Summary += ". Inspect any retained edits in the worktree before proceeding"
			return out
		}
		return freeze(ctx, w, v, st, result.Summary)
	case "check":
		input := checkInput(v, st, paths)
		_, err := taskgit.Checkout(ctx, w, input.Commit, paths.checkout)
		if err != nil {
			return failure(err, true)
		}
		input.OnPrepared = onPrepared
		ev, err := taskcheck.Run(ctx, input)
		if err != nil {
			return failure(err, errors.Is(err, taskproc.ErrIsolationUnavailable))
		}
		return checked(ev)
	case "review":
		_, err := taskgit.Checkout(ctx, w, st.Decision.Commit, paths.checkout)
		if err != nil {
			return failure(err, true)
		}
		request.Dir = paths.checkout
		r, err := e.Roles.Review(ctx, request)
		if err != nil {
			return failure(err, errors.Is(err, taskproc.ErrIsolationUnavailable))
		}
		return reviewed(v, st, r, filepath.Join(paths.journal, "stdout.log"))
	default:
		return failure(fmt.Errorf("unknown internal step %q", st.Kind), true)
	}
}

func (e *Engine) deliver(ctx context.Context, v taskflow.View, st taskflow.Step) taskdb.Outcome {
	ids, err := taskflow.DeliveryEvidence(v, *st.Decision)
	if err != nil {
		return failure(err, false)
	}
	w := workspace(v.Task)
	changed, err := taskgit.HasChanges(ctx, w, st.Decision.Commit)
	if err != nil {
		return failure(err, true)
	}
	if !changed {
		return failure(errors.New("candidate contains the same files as the base"), false)
	}
	clean, err := taskgit.AtCandidate(ctx, w, st.Decision.Commit)
	if err != nil {
		return failure(err, true)
	}
	if !clean {
		return failure(errors.New("task worktree has unpublished changes or points to another commit"), false)
	}
	d := taskflow.Delivery{Commit: st.Decision.Commit, Branch: v.Task.Branch, Summary: st.Decision.Reason, CriteriaVersion: v.Task.CriteriaVersion, EvidenceIDs: ids}
	out := outcome(d.Summary)
	out.TaskState, out.Delivery = taskflow.Delivered, &d
	return out
}

func freeze(ctx context.Context, w taskgit.Workspace, v taskflow.View, st taskflow.Step, summary string) taskdb.Outcome {
	if err := ctx.Err(); err != nil {
		return failure(err, false)
	}
	commit, err := taskgit.Freeze(ctx, w, st.ID)
	if err != nil {
		return failure(err, true)
	}
	out := outcome(summary)
	if commit != v.Task.Base && (v.Candidate == nil || v.Candidate.Commit != commit) {
		out.Candidate = &taskflow.Candidate{Commit: commit, CriteriaVersion: v.Task.CriteriaVersion}
	}
	return out
}

func checkInput(v taskflow.View, st taskflow.Step, paths stepPaths) taskcheck.Input {
	check := *st.Decision.Check
	commit := v.Task.Base
	if check.Target == "candidate" {
		commit = st.Decision.Commit
	}
	return taskcheck.Input{StepID: st.ID, Commit: commit, CriteriaVersion: st.Decision.CriteriaVersion,
		Dir: paths.checkout, Scratch: paths.scratch, JournalDir: paths.journal, LogPath: filepath.Join(paths.journal, "stdout.log"),
		Check: check, SuitePackages: v.Task.Policy.SuitePackages, Tags: v.Task.Policy.Tags}
}

func checked(ev taskflow.Evidence) taskdb.Outcome {
	summary := fmt.Sprintf("%s check passed at %s", ev.Kind, ev.Commit)
	if !ev.Passed {
		summary = fmt.Sprintf("%s check failed at %s (exit %d)", ev.Kind, ev.Commit, ev.ExitCode)
		if ev.Diagnostic != "" {
			summary = ev.Diagnostic
		} else if ev.Kind == "target" && !ev.Matched {
			summary = fmt.Sprintf("target check did not run %s %s (exit %d)", ev.Package, ev.Test, ev.ExitCode)
		}
	}
	out := outcome(summary)
	if !ev.Passed {
		out.Status = taskflow.Failed
	}
	out.Evidence = []taskflow.Evidence{ev}
	return out
}

func reviewed(v taskflow.View, st taskflow.Step, r taskagent.ReviewResult, log string) taskdb.Outcome {
	ev := taskflow.Evidence{ID: st.ID, StepID: st.ID, Commit: st.Decision.Commit, Kind: "review", LogPath: log,
		CriteriaVersion: v.Task.CriteriaVersion, Verdict: r.Verdict, Passed: r.Verdict == "pass", Findings: r.Findings}
	out := outcome("Reviewer verdict: " + r.Verdict)
	out.Evidence = []taskflow.Evidence{ev}
	return out
}

func (e *Engine) cleanup(task taskflow.Task, st taskflow.Step) error {
	p := e.paths(st)
	return errors.Join(taskgit.RemoveCheckout(workspace(task), p.checkout), os.RemoveAll(p.scratch))
}

func elapsed(st taskflow.Step, observed taskproc.Observation) time.Duration {
	result := observed.Result
	if result == nil || result.FinishedAt.IsZero() {
		return observed.Elapsed
	}
	return max(observed.Elapsed, result.FinishedAt.Sub(st.StartedAt))
}
