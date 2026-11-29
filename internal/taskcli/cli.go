// Package taskcli implements Troupe's user commands.
package taskcli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hszjj221/troupe/internal/taskdb"
	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskservice"
)

const usage = "usage: troupe start [--repo <path>] <goal> | status <id> | reply <id> <text> | pause <id> | resume [--extra-minutes <n>] [--extra-decisions <n>] <id> | cancel <id>"

func Execute(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	action := args[0]
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.SetOutput(stderr)
	useJSON := flags.Bool("json", false, "print the full task as JSON")
	var repo *string
	var extraMinutes, extraDecisions *int
	switch action {
	case "start":
		repo = flags.String("repo", "", "target Git repository")
	case "resume":
		extraMinutes = flags.Int("extra-minutes", 0, "add to the execution time budget")
		extraDecisions = flags.Int("extra-decisions", 0, "add to the Leader decision budget")
	case "status", "reply", "pause", "cancel":
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if err := flags.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	positional := flags.Args()
	switch action {
	case "start":
		if len(positional) == 0 {
			fmt.Fprintln(stderr, "start requires a goal")
			return 2
		}
	case "reply":
		if len(positional) < 2 {
			fmt.Fprintln(stderr, "reply requires a task ID and text")
			return 2
		}
	default:
		if len(positional) != 1 {
			fmt.Fprintf(stderr, "%s requires a task ID\n", action)
			return 2
		}
	}
	change := taskdb.Change{Kind: action}
	if action == "reply" {
		change.Text = strings.Join(positional[1:], " ")
	}
	if action == "resume" {
		if *extraMinutes < 0 || *extraMinutes > int((time.Duration(1<<63-1))/time.Minute) || *extraDecisions < 0 {
			fmt.Fprintln(stderr, "budget extensions must be non-negative and in range")
			return 2
		}
		change.ExtraTime = time.Duration(*extraMinutes) * time.Minute
		change.ExtraDecisions = *extraDecisions
	}
	if repo != nil {
		if *repo == "" {
			path, err := os.Getwd()
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			*repo = path
		}
		path, err := filepath.Abs(*repo)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		*repo = path
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	root, err := taskservice.StateRoot()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	client, err := taskservice.Connect(ctx, root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer client.Close()
	var v taskflow.View
	switch action {
	case "start":
		v, err = client.Start(ctx, *repo, strings.Join(positional, " "))
	case "status":
		v, err = client.Status(ctx, positional[0])
	default:
		v, err = client.Change(ctx, positional[0], change)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *useJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(v); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	} else {
		show(stdout, v)
	}
	return 0
}

func show(w io.Writer, v taskflow.View) {
	t := v.Task
	fmt.Fprintf(w, "Task %s  %s\n%s\n", t.ID, t.State, t.Goal)
	fmt.Fprintf(w, "Criteria version %d, %d/%d Leader decisions, %s execution time left\n", t.CriteriaVersion, t.Decisions, t.DecisionLimit, t.Remaining.Round(time.Second))
	if t.StateReason != "" {
		fmt.Fprintln(w, t.StateReason)
	}
	if len(t.PendingNotes) > 0 {
		fmt.Fprintf(w, "Pending user replies %d\n", len(t.PendingNotes))
	}
	if t.PauseRequested {
		fmt.Fprintln(w, "Pause requested")
	}
	if t.CancelRequested {
		fmt.Fprintln(w, "Cancellation requested")
	}
	if t.Worktree != "" {
		fmt.Fprintf(w, "Worktree %s\n", t.Worktree)
	}
	if c := v.Candidate; c != nil {
		fmt.Fprintf(w, "Candidate %s (%s)\n", c.Commit, t.Branch)
		if c.Impact != "" {
			fmt.Fprintf(w, "Impact %s (%s)\n", c.Impact, c.ImpactReason)
		}
	}
	if len(v.Steps) > 0 {
		st := v.Steps[len(v.Steps)-1]
		fmt.Fprintf(w, "Latest step %s (%s) %s\n", st.Kind, st.Status, st.Summary)
		if st.Identity != nil {
			fmt.Fprintf(w, "Step logs %s\n", st.Identity.JournalDir)
		}
	}
	for _, ev := range v.Evidence {
		result := ev.Verdict
		if result == "" {
			switch {
			case ev.Passed:
				result = "passed"
			case ev.Kind == "target" && !ev.Matched:
				result = "no matching test"
			default:
				result = "failed"
			}
		}
		fmt.Fprintf(w, "%s %s at %s (criteria %d) %s %s\n", ev.Kind, result, ev.Commit, ev.CriteriaVersion, ev.Package, ev.Test)
		fmt.Fprintf(w, "  %s\n", ev.LogPath)
		for _, finding := range ev.Findings {
			fmt.Fprintf(w, "  %s %s:%d %s\n", finding.Summary, finding.Path, finding.Line, finding.Detail)
		}
	}
	for _, d := range v.Deliveries {
		fmt.Fprintf(w, "Delivery %s (%s), criteria %d\n  %s\n", d.Commit, d.Branch, d.CriteriaVersion, d.Summary)
	}
}
