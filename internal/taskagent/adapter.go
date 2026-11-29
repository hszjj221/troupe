// Package taskagent adapts native coding agents to individual Troupe roles.
package taskagent

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskproc"
)

//go:embed schemas/*.json
var schemas embed.FS

type Request struct {
	View                                          taskflow.View
	StepID, Dir, Scratch, JournalDir, Instruction string
	OnPrepared                                    func(taskproc.Identity) error
}

type CodeResult struct {
	Summary string `json:"summary"`
}

type ReviewResult struct {
	Verdict  string             `json:"verdict"`
	Findings []taskflow.Finding `json:"findings"`
}

type Roles interface {
	Lead(context.Context, Request) (taskflow.Decision, error)
	Code(context.Context, Request) (CodeResult, error)
	Review(context.Context, Request) (ReviewResult, error)
}

type adapter struct{}

func New() Roles { return adapter{} }

func (adapter) Lead(ctx context.Context, in Request) (taskflow.Decision, error) {
	provider := in.View.Task.Policy.Leader
	r, err := run(ctx, provider, "leader", in)
	if err != nil {
		return taskflow.Decision{}, err
	}
	return ReadDecision(provider, r)
}

func (adapter) Code(ctx context.Context, in Request) (CodeResult, error) {
	provider := in.View.Task.Policy.Coder
	r, err := run(ctx, provider, "coder", in)
	if err != nil {
		return CodeResult{}, err
	}
	return ReadCode(provider, r)
}

func (adapter) Review(ctx context.Context, in Request) (ReviewResult, error) {
	provider := in.View.Task.Policy.Reviewer
	r, err := run(ctx, provider, "reviewer", in)
	if err != nil {
		return ReviewResult{}, err
	}
	return ReadReview(provider, r)
}

func ReadDecision(provider string, r taskproc.Result) (taskflow.Decision, error) {
	var d taskflow.Decision
	if err := decode(provider, r, &d); err != nil {
		return d, err
	}
	if d.Action == "" || strings.TrimSpace(d.Reason) == "" || d.CriteriaVersion < 1 {
		return d, errors.New("Leader result is missing an action, reason, or criteria version")
	}
	return d, nil
}

func ReadCode(provider string, r taskproc.Result) (CodeResult, error) {
	var result CodeResult
	if err := decode(provider, r, &result); err != nil {
		return result, err
	}
	if strings.TrimSpace(result.Summary) == "" {
		return result, errors.New("Coder result is missing a summary")
	}
	return result, nil
}

func ReadReview(provider string, r taskproc.Result) (ReviewResult, error) {
	var review ReviewResult
	if err := decode(provider, r, &review); err != nil {
		return review, err
	}
	if review.Findings == nil {
		return review, errors.New("Reviewer result must include a findings array")
	}
	switch review.Verdict {
	case "pass":
	case "changes_requested", "needs_evidence":
		if len(review.Findings) == 0 {
			return review, errors.New("a review requesting changes or evidence must include findings")
		}
	default:
		return review, errors.New("invalid Reviewer verdict")
	}
	for _, finding := range review.Findings {
		if strings.TrimSpace(finding.Summary) == "" || strings.TrimSpace(finding.Detail) == "" || finding.Line < 0 {
			return review, errors.New("invalid Reviewer finding")
		}
	}
	return review, nil
}

func decode(provider string, r taskproc.Result, out any) error {
	if r.Canceled || r.ExitCode != 0 {
		return fmt.Errorf("%s exited with code %d (stdout %s, stderr %s)", provider, r.ExitCode, r.Stdout, r.Stderr)
	}
	f, err := os.Open(r.Stdout)
	if err != nil {
		return err
	}
	defer f.Close()
	var raw []byte
	switch provider {
	case "codex":
		raw, err = codexOutput(f)
	case "claude":
		raw, err = claudeOutput(f)
	default:
		return fmt.Errorf("unsupported provider %q", provider)
	}
	if err != nil {
		return fmt.Errorf("parse %s result at %s: %w", provider, r.Stdout, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if !json.Valid(raw) {
		return errors.New("Agent returned invalid structured JSON")
	}
	return decoder.Decode(out)
}

func run(ctx context.Context, provider, role string, in Request) (taskproc.Result, error) {
	if in.OnPrepared == nil {
		return taskproc.Result{}, errors.New("process identity must be saved before Agent start")
	}
	if provider != "codex" && provider != "claude" {
		return taskproc.Result{}, fmt.Errorf("unsupported provider %q", provider)
	}
	executable, err := exec.LookPath(provider)
	if err != nil {
		return taskproc.Result{}, err
	}
	schema, err := schemas.ReadFile("schemas/" + role + ".json")
	if err != nil {
		return taskproc.Result{}, err
	}
	prompt, err := rolePrompt(role, in)
	if err != nil {
		return taskproc.Result{}, err
	}
	inputPath := filepath.Join(in.JournalDir, "prompt.txt")
	if err := os.WriteFile(inputPath, []byte(prompt), 0600); err != nil {
		return taskproc.Result{}, err
	}
	env := append(os.Environ(), "TMPDIR="+in.Scratch, "XDG_CACHE_HOME="+in.Scratch, "PWD="+in.Dir)
	var args []string
	if provider == "codex" {
		args, env, err = codexCommand(in, schema, env)
	} else {
		args, env = claudeCommand(in, role, schema, env)
	}
	if err != nil {
		return taskproc.Result{}, err
	}
	roots := []string{in.Scratch}
	if role == "coder" {
		roots = append(roots, in.Dir)
	}
	p, err := taskproc.Prepare(ctx, taskproc.Spec{StepID: in.StepID, Command: executable, Args: args, Env: env, Dir: in.Dir, Scratch: in.Scratch, JournalDir: in.JournalDir,
		Stdout: filepath.Join(in.JournalDir, "stdout.log"), Stderr: filepath.Join(in.JournalDir, "stderr.log"), Stdin: inputPath, WriteRoots: roots})
	if err != nil {
		return taskproc.Result{}, err
	}
	stop := func(err error) (taskproc.Result, error) {
		stopping, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return taskproc.Result{}, errors.Join(err, p.Stop(stopping))
	}
	if err := in.OnPrepared(p.Identity()); err != nil {
		return stop(err)
	}
	if err := p.Start(); err != nil {
		return stop(err)
	}
	return p.Wait(ctx)
}

func rolePrompt(role string, in Request) (string, error) {
	var prompt string
	switch role {
	case "leader":
		prompt = `You are the Troupe Leader. Inspect relevant files in this checkout before deciding.
Choose one next action: code (give a concrete instruction), check (choose the configured suite or an exact Go package and complete test name), review, ask (give a specific question when a material decision requires the user), deliver, or block.
Use current criteria_version on every action. For a candidate check, review or delivery, copy the full current candidate commit. Use null for check on non-check actions and empty strings or arrays for inapplicable fields. 
You can reproduce a failure on base, ask the Coder for a regression, or rework after a failed check or review. Treat latest user notes as requirements. Evidence exists only if present in the record. Choose deliver only when the required suite and a directly relevant target test passed on the current candidate and criteria; cite at least the target evidence ID.
Whenever the candidate's impact is unassessed, inspect git diff against Task.Base. Report small only for a clearly bounded change. Mark a public contract, storage format, important default, or cross-module behavior change large, and incomplete impact understanding uncertain. Include the current commit and rationale. Large or uncertain changes, including a task marked RequiredReview after later rework, require an independent passing review of the current candidate. Judge the next step yourself.`
	case "coder":
		prompt = `You are the Troupe Coder. Read the task and apply the Leader's instruction in this working directory. Implement the appropriate code and regression coverage. Leave changes in the worktree for Troupe to freeze. Do not commit or change Branch. Report the actual work and any limitation in the summary.`
	case "reviewer":
		prompt = `You are the independent Troupe Reviewer. Read the user goal and latest notes. Inspect the actual diff from Task.Base to Candidate.Commit in this detached checkout. Use only the supplied matching evidence and what you can verify from the files. Return pass when the change meets the requirements, changes_requested for actionable defects, or needs_evidence where verification is insufficient. Give specific findings with a path and line where applicable. Do not edit the checkout.`
	default:
		return "", fmt.Errorf("unknown role %q", role)
	}
	type stepSummary struct{ Kind, Status, Summary string }
	steps := make([]stepSummary, 0, len(in.View.Steps))
	for _, step := range in.View.Steps {
		steps = append(steps, stepSummary{step.Kind, step.Status, step.Summary})
	}
	input, err := json.Marshal(struct {
		Task        taskflow.Task
		Candidate   *taskflow.Candidate
		Steps       []stepSummary
		Evidence    []taskflow.Evidence
		Instruction string
	}{in.View.Task, in.View.Candidate, steps, in.View.Evidence, in.Instruction})
	if err != nil {
		return "", err
	}
	return prompt + "\n\nTroupe task record as JSON:\n" + string(input), nil
}
