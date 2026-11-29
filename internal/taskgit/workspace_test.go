package taskgit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func repoFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gitTest(t, root, "init", "-q")
	write(t, root, "file", "base")
	gitTest(t, root, "add", ".")
	gitTest(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "base")
	return root
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestFreezeOwnsOnlyTaskBranch(t *testing.T) {
	root := repoFixture(t)
	write(t, root, "file", "user work")
	write(t, root, "pending", "staged")
	gitTest(t, root, "add", "pending")
	status := gitTest(t, root, "status", "--porcelain")
	repo, err := Resolve(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	w, err := Prepare(t.Context(), repo, "task1", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, w.Path, "file", "candidate")
	commit, err := Freeze(t.Context(), w, "step1")
	if err != nil {
		t.Fatal(err)
	}
	if commit == repo.Head || gitTest(t, root, "rev-parse", w.Branch) != commit {
		t.Fatal("candidate not recorded")
	}
	content, err := os.ReadFile(filepath.Join(root, "file"))
	if err != nil || string(content) != "user work" {
		t.Fatalf("user file changed: %q %v", content, err)
	}
	if gitTest(t, root, "rev-parse", "HEAD") != repo.Head || gitTest(t, root, "status", "--porcelain") != status {
		t.Fatal("source checkout changed")
	}
}

func TestFreezeIsRecoverableByStep(t *testing.T) {
	repo, err := Resolve(t.Context(), repoFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	w, err := Prepare(t.Context(), repo, "task2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, w.Path, "file", "candidate")
	commit, err := Freeze(t.Context(), w, "step2")
	if err != nil {
		t.Fatal(err)
	}
	write(t, w.Path, "file", "later edit")
	recovered, found, err := FrozenCommit(t.Context(), w, "step2")
	if err != nil || !found || recovered != commit {
		t.Fatalf("recovery: %q %t %v", recovered, found, err)
	}
	second, err := Freeze(t.Context(), w, "step2")
	if err != nil || second != commit {
		t.Fatalf("retry: %q, %v", second, err)
	}
}
