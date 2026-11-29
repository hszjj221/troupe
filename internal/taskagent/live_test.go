//go:build darwin

package taskagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskgit"
)

func TestNativeRoles(t *testing.T) {
	if os.Getenv("TROUPE_LIVE_PROBE") != "1" {
		t.Skip("set TROUPE_LIVE_PROBE=1 to use local Agent logins")
	}
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			runNativeRoles(t, provider)
		})
	}
}

func runNativeRoles(t *testing.T, provider string) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "number.txt"), []byte("53\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("-c", "user.name=Troupe", "-c", "user.email=troupe@example.test", "commit", "-qm", "base")
	repo, err := taskgit.Resolve(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	w, err := taskgit.Prepare(ctx, repo, "native", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	v := taskflow.View{Task: taskflow.Task{Goal: "Change number.txt from 53 to 54, preserving its trailing newline.", Base: repo.Head, CriteriaVersion: 1, Policy: taskflow.Policy{Leader: provider, Coder: provider, Reviewer: provider}}}
	r := requestFixture(t, "lead", w.Path)
	r.View = v
	roles := New()
	d, err := roles.Lead(ctx, r)
	if err != nil || d.Action != "code" || taskflow.ValidateDecision(v, d) != nil {
		t.Fatalf("Lead %+v %v", d, err)
	}
	t.Log("Leader returned a valid code action")
	r = requestFixture(t, "code", w.Path)
	r.View = v
	r.Instruction = "Update number.txt to contain 54 and a newline. This is a fixture, no additional changes are needed."
	code, err := roles.Code(ctx, r)
	contents, readErr := os.ReadFile(filepath.Join(w.Path, "number.txt"))
	if err != nil || readErr != nil || string(contents) != "54\n" {
		t.Fatalf("Code %+v %v, fixture %q %v", code, err, contents, readErr)
	}
	t.Log("Coder modified the fixture")
	candidate, err := taskgit.Freeze(ctx, w, "code")
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(t.TempDir(), "detached")
	clean, err := taskgit.Checkout(ctx, w, candidate, checkout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := clean(); err != nil {
			t.Error(err)
		}
	})
	r = requestFixture(t, "review", checkout)
	r.View = v
	r.View.Candidate = &taskflow.Candidate{Commit: candidate, CriteriaVersion: 1}
	r.Instruction = "Review this minimal two-line diff for the fixture goal."
	result, err := roles.Review(ctx, r)
	if err != nil || result.Verdict == "" {
		t.Fatalf("Review %+v %v", result, err)
	}
	t.Logf("Independent Reviewer returned %q for %s", result.Verdict, candidate)
}
