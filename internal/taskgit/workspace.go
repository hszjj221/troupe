// Package taskgit owns task branches and revision-specific checkouts.
package taskgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type Repo struct{ Root, Head string }
type Workspace struct {
	Repo         Repo
	Path, Branch string
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var objectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func Resolve(ctx context.Context, path string) (Repo, error) {
	root, err := git(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return Repo{}, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return Repo{}, err
	}
	head, err := git(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	return Repo{Root: root, Head: head}, err
}

func Prepare(ctx context.Context, repo Repo, taskID, stateRoot string) (Workspace, error) {
	if !safeID.MatchString(taskID) || !objectID.MatchString(repo.Head) {
		return Workspace{}, errors.New("invalid task ID or starting commit")
	}
	parent := filepath.Join(stateRoot, "workspaces")
	if err := os.MkdirAll(parent, 0700); err != nil {
		return Workspace{}, err
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return Workspace{}, err
	}
	w := Workspace{Repo: repo, Path: filepath.Join(parent, taskID), Branch: "troupe/" + taskID}
	if _, err := os.Lstat(w.Path); err == nil {
		_, err = w.admin(ctx)
		return w, err
	} else if !errors.Is(err, os.ErrNotExist) {
		return Workspace{}, err
	}
	ref := "refs/heads/" + w.Branch
	value, err := git(ctx, repo.Root, "rev-parse", "--verify", "--quiet", ref)
	if err == nil {
		if value != repo.Head {
			return Workspace{}, errors.New("existing task branch has unexpected history")
		}
		_, err = git(ctx, repo.Root, "worktree", "add", "--", w.Path, w.Branch)
	} else {
		_, err = git(ctx, repo.Root, "worktree", "add", "-b", w.Branch, "--", w.Path, repo.Head)
	}
	if err != nil {
		return Workspace{}, err
	}
	_, err = w.admin(ctx)
	return w, err
}

func Checkout(ctx context.Context, w Workspace, commit, target string) (func() error, error) {
	if !objectID.MatchString(commit) || !filepath.IsAbs(target) {
		return nil, errors.New("checkout requires a full commit and absolute destination")
	}
	if _, err := git(ctx, w.Repo.Root, "worktree", "add", "--detach", "--", target, commit); err != nil {
		return nil, err
	}
	return func() error { return RemoveCheckout(w, target) }, nil
}

func RemoveCheckout(w Workspace, target string) error {
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if !filepath.IsAbs(target) || target == w.Path || target == w.Repo.Root {
		return errors.New("cannot remove a primary or task worktree")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := git(ctx, w.Repo.Root, "worktree", "remove", "--force", "--", target)
	return err
}

func HasChanges(ctx context.Context, w Workspace, commit string) (bool, error) {
	if !objectID.MatchString(commit) || !objectID.MatchString(w.Repo.Head) {
		return false, errors.New("invalid comparison revisions")
	}
	base, err := git(ctx, w.Repo.Root, "rev-parse", w.Repo.Head+"^{tree}")
	if err != nil {
		return false, err
	}
	current, err := git(ctx, w.Repo.Root, "rev-parse", commit+"^{tree}")
	return base != current, err
}

// Use the registration in the source repository. The agent can replace the
// worktree's .git file, which must not redirect Troupe's administrative writes.
func (w Workspace) admin(ctx context.Context) (string, error) {
	st, err := os.Lstat(w.Path)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", errors.New("task workspace is not a directory")
	}
	common, err := git(ctx, w.Repo.Root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	registrations := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(registrations)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(registrations, entry.Name())
		contents, err := os.ReadFile(filepath.Join(dir, "gitdir"))
		if err != nil {
			continue
		}
		file := strings.TrimSuffix(string(contents), "\n")
		if file != filepath.Join(w.Path, ".git") {
			continue
		}
		ref, err := git(ctx, w.Repo.Root, "--git-dir="+dir, "symbolic-ref", "HEAD")
		if err != nil {
			return "", err
		}
		if ref != "refs/heads/"+w.Branch {
			return "", errors.New("task workspace points at a different branch")
		}
		return dir, nil
	}
	return "", errors.New("task workspace registration is missing")
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := gitCommand(ctx, dir, args...)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	args = append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	return cmd
}

// AtCandidate verifies that the task branch and working files match a frozen revision.
func AtCandidate(ctx context.Context, w Workspace, commit string) (bool, error) {
	admin, err := w.admin(ctx)
	if err != nil {
		return false, err
	}
	head, err := git(ctx, w.Repo.Root, "--git-dir="+admin, "rev-parse", "--verify", "HEAD")
	if err != nil || head != commit {
		return false, err
	}
	status, err := git(ctx, w.Repo.Root, "--git-dir="+admin, "--work-tree="+w.Path, "status", "--porcelain", "--untracked-files=normal")
	return status == "", err
}
