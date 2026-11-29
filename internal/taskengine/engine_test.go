package taskengine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hszjj221/troupe/internal/taskagent"
	"github.com/hszjj221/troupe/internal/taskcheck"
	"github.com/hszjj221/troupe/internal/taskdb"
	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskgit"
	"github.com/hszjj221/troupe/internal/taskproc"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "__step-worker" {
		os.Exit(taskproc.Worker(os.Args[2]))
	}
	if len(os.Args) > 2 && os.Args[1] == "__go-check" {
		os.Exit(taskcheck.Worker(os.Args[2:]))
	}
	os.Exit(m.Run())
}

type scriptedRoles struct {
	cook   func(context.Context, taskagent.Request) (taskagent.CodeResult, error)
	lead   func(context.Context, taskagent.Request) (taskflow.Decision, error)
	review func(context.Context, taskagent.Request) (taskagent.ReviewResult, error)
}

func (f scriptedRoles) Lead(ctx context.Context, r taskagent.Request) (taskflow.Decision, error) {
	return f.lead(ctx, r)
}
func (f scriptedRoles) Code(ctx context.Context, r taskagent.Request) (taskagent.CodeResult, error) {
	return f.cook(ctx, r)
}
func (f scriptedRoles) Review(ctx context.Context, r taskagent.Request) (taskagent.ReviewResult, error) {
	return f.review(ctx, r)
}

func project(t *testing.T, brokenSuite bool) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	test := "package fixture\nimport \"testing\"\nfunc TestRegression(t *testing.T){if Value!=42 {t.Fatal(Value)}}\n"
	if brokenSuite {
		test += "func TestKnownFailure(t *testing.T){t.Fatal(\"suite failure\")}\n"
	}
	for path, content := range map[string]string{"go.mod": "module example.org/fixture\n\ngo 1.25\n", "fix.go": "package fixture\nconst Value=12\n", "fix_test.go": test} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("-c", "user.name=Troupe", "-c", "user.email=troupe@example.test", "commit", "-qm", "initial")
	return dir
}

func engineFixture(t *testing.T, roles taskagent.Roles, brokenSuite bool) (*Engine, *taskdb.Store, taskgit.Repo, string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("macOS runner")
	}
	repo, err := taskgit.Resolve(t.Context(), project(t, brokenSuite))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	s, err := taskdb.Open(filepath.Join(root, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Create(t.Context(), taskflow.Task{ID: "fixture", Goal: "fix", Repo: repo.Root, Base: repo.Head, CriteriaVersion: 1, DecisionLimit: 30, Remaining: 3 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	return New(Dependencies{Store: s, Roles: roles, StateRoot: root}), s, repo, root
}

type action struct{ kind, arg string }

func nextActions(t *testing.T, actions ...action) func(context.Context, taskagent.Request) (taskflow.Decision, error) {
	t.Helper()
	return func(_ context.Context, r taskagent.Request) (taskflow.Decision, error) {
		t.Helper()
		if len(actions) == 0 {
			t.Fatal("unexpected Leader call")
		}
		a := actions[0]
		actions = actions[1:]
		d := taskflow.Decision{Action: a.kind, Reason: a.kind, CriteriaVersion: r.View.Task.CriteriaVersion}
		if c := r.View.Candidate; c != nil {
			d.Commit = c.Commit
		}
		switch a.kind {
		case "check":
			d.Check = &taskflow.CheckRequest{Kind: a.arg, Target: "candidate"}
			if r.View.Candidate == nil {
				d.Check.Target = "base"
			}
			if a.arg == "target" {
				d.Check.Package, d.Check.Test = "example.org/fixture", "TestRegression"
			}
		case "review":
			if a.arg != "" {
				d.Impact, d.ImpactReason = a.arg, "changed behavior"
			}
		case "deliver":
			if a.arg != "" {
				d.Impact, d.ImpactReason = a.arg, "limited private change"
			}
			for _, ev := range r.View.Evidence {
				if ev.Kind == "target" && ev.Passed && ev.Commit == d.Commit && ev.CriteriaVersion == d.CriteriaVersion {
					d.EvidenceIDs = append(d.EvidenceIDs, ev.ID)
				}
			}
		case "code", "ask":
			d.Instruction = a.arg
		}
		return d, nil
	}
}

func change(_ context.Context, r taskagent.Request) (taskagent.CodeResult, error) {
	return taskagent.CodeResult{Summary: r.Instruction}, os.WriteFile(filepath.Join(r.Dir, "fix.go"), []byte("package fixture\nconst Value=42\n// "+r.Instruction+"\n"), 0600)
}

func drive(t *testing.T, e *Engine, s *taskdb.Store) taskflow.View {
	t.Helper()
	for range 40 {
		v, err := s.View(t.Context(), "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if v.Task.State != taskflow.Queued {
			return v
		}
		if err := e.Advance(t.Context(), v.Task.ID); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("did not reach a resting state")
	return taskflow.View{}
}

func TestLeaderCanReproduceThenReworkAfterReview(t *testing.T) {
	roles := scriptedRoles{cook: change, lead: nextActions(t, action{"check", "target"}, action{"code", "first"}, action{"check", "target"}, action{"check", "suite"}, action{"review", "large"}, action{"code", "second"}, action{"check", "target"}, action{"check", "suite"}, action{"review", "small"}, action{"deliver", ""})}
	reviews := 0
	roles.review = func(_ context.Context, r taskagent.Request) (taskagent.ReviewResult, error) {
		reviews++
		if reviews == 1 {
			return taskagent.ReviewResult{Verdict: "changes_requested", Findings: []taskflow.Finding{{Summary: "first pass", Detail: "rework"}}}, nil
		}
		return taskagent.ReviewResult{Verdict: "pass"}, nil
	}
	e, s, repo, _ := engineFixture(t, roles, false)
	v := drive(t, e, s)
	if v.Task.State != taskflow.Delivered || reviews != 2 || !v.Task.RequiredReview || len(v.Deliveries) != 1 || len(v.Deliveries[0].EvidenceIDs) != 3 {
		t.Fatalf("deliverable: %+v", v)
	}
	if v.Evidence[0].Commit != repo.Head || !v.Evidence[0].Matched || v.Evidence[0].Passed {
		t.Fatalf("expected forensic baseline: %+v", v.Evidence[0])
	}
	for _, id := range v.Deliveries[0].EvidenceIDs {
		for _, ev := range v.Evidence {
			if ev.ID == id && (ev.Commit != v.Deliveries[0].Commit || ev.CriteriaVersion != v.Deliveries[0].CriteriaVersion) {
				t.Fatalf("stale evidence: %+v", ev)
			}
		}
	}
}

func TestSmallChangeDeliversWithoutMandatoryReview(t *testing.T) {
	roles := scriptedRoles{cook: change, lead: nextActions(t, action{"code", "fix"}, action{"check", "target"}, action{"check", "suite"}, action{"deliver", "small"})}
	e, s, _, _ := engineFixture(t, roles, false)
	v := drive(t, e, s)
	if v.Task.State != taskflow.Delivered || v.Task.RequiredReview || len(v.Deliveries) != 1 {
		t.Fatalf("deliverable: %+v", v)
	}
}

func TestFailedRequiredSuiteBlocksDespitePassingRegression(t *testing.T) {
	roles := scriptedRoles{cook: change, lead: nextActions(t, action{"code", "fix"}, action{"check", "target"}, action{"check", "suite"}, action{"deliver", "small"}, action{"block", ""})}
	e, s, _, _ := engineFixture(t, roles, true)
	v := drive(t, e, s)
	if v.Task.State != taskflow.Blocked || len(v.Deliveries) != 0 || len(v.Evidence) != 2 || !v.Evidence[0].Passed || v.Evidence[1].Passed {
		t.Fatalf("evidence: %+v", v)
	}
	for _, step := range v.Steps {
		if step.Kind == "reject_decision" && strings.Contains(step.Summary, "passing required suite") {
			return
		}
	}
	t.Fatal("suite failure was not explained")
}

func TestAppliesReplyBeforeNextDecision(t *testing.T) {
	var s *taskdb.Store
	calls := 0
	roles := scriptedRoles{lead: func(ctx context.Context, r taskagent.Request) (taskflow.Decision, error) {
		calls++
		if calls == 1 {
			if err := s.Command(ctx, "fixture", taskdb.Change{Kind: "reply", Text: "better requirement"}); err != nil {
				return taskflow.Decision{}, err
			}
		} else if r.View.Task.CriteriaVersion != 2 || len(r.View.Task.Notes) != 1 || r.View.Task.Notes[0] != "better requirement" {
			t.Fatalf("reply missing: %+v", r.View.Task)
		}
		return taskflow.Decision{Action: "ask", Reason: "missing detail", Instruction: "which branch?", CriteriaVersion: r.View.Task.CriteriaVersion}, nil
	}}
	e, store, _, _ := engineFixture(t, roles, false)
	s = store
	v := drive(t, e, s)
	if calls != 2 || v.Task.State != taskflow.WaitingUser || v.Task.StateReason != "which branch?" {
		t.Fatalf("unexpected task: %+v", v)
	}
}

func TestRecoveryDoesNotRepeatUnknownWrite(t *testing.T) {
	roles := scriptedRoles{lead: nextActions(t, action{"code", "original write"}, action{"ask", "next requirement?"})}
	e, s, _, root := engineFixture(t, roles, false)
	for range 2 {
		if err := e.Advance(t.Context(), "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	v, err := s.View(t.Context(), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	step, err := s.Begin(t.Context(), v.Task.ID, "code", v.PendingDecision)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("/bin/sleep", "120")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	journal := filepath.Join(root, "crashed-step")
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(journal, "started"), []byte("true"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRunning(t.Context(), step.ID, taskproc.Identity{StepID: step.ID, ProcessGroup: child.Process.Pid, JournalDir: journal}); err != nil {
		t.Fatal(err)
	}
	if err := e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	v, err = s.View(t.Context(), "fixture")
	if err != nil || v.Task.State != taskflow.Blocked {
		t.Fatalf("active writer not held: %+v %v", v, err)
	}
	if err := os.WriteFile(filepath.Join(v.Task.Worktree, "recover.txt"), []byte("previous writer"), 0600); err != nil {
		t.Fatal(err)
	}
	elapsed := 2 * time.Second
	if err := os.WriteFile(filepath.Join(journal, "elapsed.json"), []byte("2000000000"), 0600); err != nil {
		t.Fatal(err)
	}
	before := v.Task.Remaining
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if err := e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	v = drive(t, e, s)
	if before-v.Task.Remaining < elapsed {
		t.Fatalf("recovered runtime was not charged: %v of %v", before-v.Task.Remaining, elapsed)
	}
	if v.Task.State != taskflow.WaitingUser || v.Candidate == nil || v.Steps[2].Status != taskflow.Interrupted {
		t.Fatalf("unknown state was not preserved: %+v", v)
	}
}
