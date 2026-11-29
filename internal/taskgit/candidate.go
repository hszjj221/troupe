package taskgit

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

func Freeze(ctx context.Context, w Workspace, stepID string) (string, error) {
	previous, found, err := FrozenCommit(ctx, w, stepID)
	if found || err != nil {
		return previous, err
	}
	admin, err := w.admin(ctx)
	if err != nil {
		return "", err
	}
	run := func(args ...string) (string, error) {
		return git(ctx, w.Repo.Root, append([]string{"--git-dir=" + admin, "--work-tree=" + w.Path}, args...)...)
	}
	branch := "refs/heads/" + w.Branch
	parent, err := run("rev-parse", "--verify", branch+"^{commit}")
	if err != nil {
		return "", err
	}
	// Git add without a pathspec operates on the entire explicit worktree.
	if _, err := run("add", "--all"); err != nil {
		return "", err
	}
	tree, err := run("write-tree")
	if err != nil {
		return "", err
	}
	parentTree, err := run("rev-parse", parent+"^{tree}")
	if err != nil {
		return "", err
	}
	commit := parent
	if tree != parentTree {
		commit, err = run("-c", "user.name=Troupe", "-c", "user.email=troupe@localhost", "commit-tree", tree, "-p", parent, "-m", "Troupe candidate "+stepID)
		if err != nil {
			return "", err
		}
	}
	cmd := gitCommand(ctx, w.Repo.Root, "update-ref", "--stdin")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("start\nupdate %s %s %s\ncreate refs/troupe/steps/%s %s\nprepare\ncommit\n", branch, commit, parent, stepID, commit))
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("publish candidate: %w: %s", err, out)
	}
	return commit, nil
}

func FrozenCommit(ctx context.Context, w Workspace, stepID string) (string, bool, error) {
	if !safeID.MatchString(stepID) {
		return "", false, errors.New("invalid step ID")
	}
	ref := "refs/troupe/steps/" + stepID
	commit, err := git(ctx, w.Repo.Root, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	return commit, true, nil
}
