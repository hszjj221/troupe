// Package taskflow defines the actions and evidence a task service accepts.
package taskflow

import (
	"time"

	"github.com/hszjj221/troupe/internal/taskproc"
)

const (
	Queued      = "queued"
	Running     = "running"
	WaitingUser = "waiting_user"
	Blocked     = "blocked"
	Paused      = "paused"
	Canceled    = "canceled"
	Delivered   = "delivered"

	Prepared    = "prepared"
	Succeeded   = "succeeded"
	Failed      = "failed"
	Interrupted = "interrupted"
)

type Policy struct {
	Leader, Coder, Reviewer string
	SuitePackages, Tags     []string
}

type Task struct {
	ID, Goal, Repo, Base, Worktree, Branch, State, StateReason string
	Notes, PendingNotes                                        []string
	CriteriaVersion, Decisions, DecisionLimit                  int
	RequiredReview, PauseRequested, CancelRequested            bool
	Remaining                                                  time.Duration
	Policy                                                     Policy
}

type Candidate struct {
	Commit               string
	CriteriaVersion      int
	Impact, ImpactReason string
}

type CheckRequest struct {
	Kind    string `json:"kind"`
	Target  string `json:"target"`
	Package string `json:"package"`
	Test    string `json:"test"`
}

type Decision struct {
	Action          string        `json:"action"`
	Reason          string        `json:"reason"`
	Instruction     string        `json:"instruction"`
	Commit          string        `json:"commit"`
	Impact          string        `json:"impact"`
	ImpactReason    string        `json:"impact_reason"`
	CriteriaVersion int           `json:"criteria_version"`
	Check           *CheckRequest `json:"check"`
	EvidenceIDs     []string      `json:"evidence_ids"`
}

type Step struct {
	ID, TaskID, Kind, Status, Summary string
	Decision, NextDecision            *Decision
	Identity                          *taskproc.Identity
	StartedAt                         time.Time
}

type Evidence struct {
	ID, StepID, Commit, Kind, LogPath, Test, Package, Verdict string
	CriteriaVersion, ExitCode                                 int
	Matched, Passed                                           bool
	Findings                                                  []Finding
	Command                                                   []string
	Diagnostic                                                string
}

type Finding struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Summary string `json:"summary"`
	Detail  string `json:"detail"`
}

type Delivery struct {
	Commit, Branch, Summary string
	CriteriaVersion         int
	EvidenceIDs             []string
}

type View struct {
	Task            Task
	Candidate       *Candidate
	PendingDecision *Decision
	Steps           []Step
	Evidence        []Evidence
	Deliveries      []Delivery
}
