package taskcheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskgit"
	"github.com/hszjj221/troupe/internal/taskproc"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "__step-worker" {
		os.Exit(taskproc.Worker(os.Args[2]))
	}
	if len(os.Args) > 2 && os.Args[1] == "__go-check" {
		os.Exit(Worker(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func testRepo(t *testing.T) (taskgit.Repo, taskgit.Workspace) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("macOS runner")
	}
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = root
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	files := map[string]string{"go.mod": "module example.org/fixture\n\ngo 1.25\n", "fix.go": "package fixture\nconst Value = 12\n", "fix_test.go": "package fixture\nimport \"testing\"\nfunc TestRegression(t *testing.T) { if Value != 42 { t.Fatal(Value) } }\n"}
	for name, s := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "base")
	repo, err := taskgit.Resolve(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	w, err := taskgit.Prepare(t.Context(), repo, "fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return repo, w
}

func checkRevision(t *testing.T, w taskgit.Workspace, commit, test string) taskflow.Evidence {
	t.Helper()
	root := t.TempDir()
	dir, scratch, journal := filepath.Join(root, "checkout"), filepath.Join(root, "scratch"), filepath.Join(root, "journal")
	for _, path := range []string{scratch, journal} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	clean, err := taskgit.Checkout(t.Context(), w, commit, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := clean(); err != nil {
			t.Error(err)
		}
	})
	called := false
	ev, err := Run(t.Context(), Input{StepID: "check", Commit: commit, CriteriaVersion: 1, Dir: dir, Scratch: scratch, JournalDir: journal, LogPath: filepath.Join(journal, "stdout"), Check: taskflow.CheckRequest{Kind: "target", Target: "candidate", Package: "example.org/fixture", Test: test}, OnPrepared: func(id taskproc.Identity) error {
		called = true
		observed, err := taskproc.Observe(id)
		if err != nil || observed.Started {
			t.Fatalf("process ran before durable intent: %+v %v", observed, err)
		}
		return nil
	}})
	if err != nil || !called {
		t.Fatalf("check did not run: %+v %v", ev, err)
	}
	if ev.Passed && !strings.Contains(ev.Test, test) {
		t.Fatalf("wrong test: %+v", ev)
	}
	return ev
}

func TestCheckUsesExactCommit(t *testing.T) {
	repo, w := testRepo(t)
	if err := os.WriteFile(filepath.Join(w.Path, "fix.go"), []byte("package fixture\nconst Value = 42\n"), 0600); err != nil {
		t.Fatal(err)
	}
	candidate, err := taskgit.Freeze(t.Context(), w, "candidate")
	if err != nil {
		t.Fatal(err)
	}
	base := checkRevision(t, w, repo.Head, "TestRegression")
	fixed := checkRevision(t, w, candidate, "TestRegression")
	if base.Commit != repo.Head || !base.Matched || base.Passed || fixed.Commit != candidate || !fixed.Matched || !fixed.Passed {
		t.Fatalf("base %+v\ncandidate %+v", base, fixed)
	}
}

func TestMissingTargetIsNotPass(t *testing.T) {
	repo, w := testRepo(t)
	e := checkRevision(t, w, repo.Head, "TestDoesNotExist")
	if e.ExitCode != 0 || e.Passed || e.Matched {
		t.Fatalf("missing test gave evidence: %+v", e)
	}
}

func TestCheckCannotUseTestsOutsideTaskCheckout(t *testing.T) {
	repo, w := testRepo(t)
	root := t.TempDir()
	dir, scratch, journal := filepath.Join(root, "checkout"), filepath.Join(root, "scratch"), filepath.Join(root, "journal")
	for _, path := range []string{scratch, journal} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	clean, err := taskgit.Checkout(t.Context(), w, repo.Head, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := clean(); err != nil {
			t.Error(err)
		}
	})
	e, err := Run(t.Context(), Input{StepID: "outside", Commit: repo.Head, CriteriaVersion: 1, Dir: dir, Scratch: scratch, JournalDir: journal, LogPath: filepath.Join(journal, "stdout"),
		Check: taskflow.CheckRequest{Kind: "target", Target: "candidate", Package: "strings", Test: "TestToUpper"}, OnPrepared: func(taskproc.Identity) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if e.ExitCode == 0 || e.Matched || e.Passed {
		t.Fatalf("outside package used as project evidence: %+v", e)
	}
}
