package taskflow

import (
	"errors"
	"fmt"
	"strings"
)

func ValidateDecision(view View, d Decision) error {
	if d.CriteriaVersion != view.Task.CriteriaVersion {
		return fmt.Errorf("decision applies to criteria version %d, current version is %d", d.CriteriaVersion, view.Task.CriteriaVersion)
	}
	if strings.TrimSpace(d.Reason) == "" {
		return errors.New("decision reason is required")
	}
	candidate := view.Candidate
	if d.Impact != "" || d.ImpactReason != "" {
		if _, ok := AssessedCandidate(view, d); !ok {
			return errors.New("impact requires the current candidate, a valid level, and a rationale")
		}
	}

	if d.Action != "check" && d.Check != nil {
		return errors.New("check parameters require a check action")
	}
	switch d.Action {
	case "code", "ask":
		if strings.TrimSpace(d.Instruction) == "" {
			return fmt.Errorf("%s requires an instruction", d.Action)
		}
	case "check":
		if d.Check == nil {
			return errors.New("check requires a request")
		}
		if err := ValidateCheck(*d.Check); err != nil {
			return err
		}
		if d.Check.Target == "candidate" && (candidate == nil || d.Commit != candidate.Commit) {
			return errors.New("select the current candidate for the check")
		}
	case "review", "deliver":
		if candidate == nil || d.Commit != candidate.Commit {
			return fmt.Errorf("%s requires the current candidate", d.Action)
		}
	case "block":
	default:
		return fmt.Errorf("unknown decision action %q", d.Action)
	}
	if d.Commit != "" && (candidate == nil || d.Commit != candidate.Commit) &&
		!(d.Action == "check" && d.Check.Target == "base" && d.Commit == view.Task.Base) {
		return errors.New("decision refers to a different revision")
	}
	return nil
}

func ValidateCheck(check CheckRequest) error {
	if check.Target != "base" && check.Target != "candidate" {
		return errors.New("check target must be base or candidate")
	}
	switch check.Kind {
	case "suite":
		if check.Package != "" || check.Test != "" {
			return errors.New("suite uses the configured packages")
		}
	case "target":
		if check.Package == "" || strings.HasPrefix(check.Package, ".") || strings.HasPrefix(check.Package, "-") ||
			strings.Contains(check.Package, "...") || strings.ContainsAny(check.Package, " \t\r\n\\@") {
			return errors.New("target check requires an exact Go import path")
		}
		if !strings.HasPrefix(check.Test, "Test") || strings.ContainsAny(check.Test, "\r\n") {
			return errors.New("target check requires a complete Go test name")
		}
		for _, part := range strings.Split(check.Test, "/") {
			if part == "" {
				return errors.New("target test path has an empty component")
			}
		}
	default:
		return fmt.Errorf("unknown check kind %q", check.Kind)
	}
	return nil
}

func knownImpact(impact string) bool {
	return impact == "small" || impact == "large" || impact == "uncertain"
}

// AssessedCandidate validates and applies the assessment independently of the action.
func AssessedCandidate(view View, d Decision) (Candidate, bool) {
	if view.Candidate == nil || view.Candidate.Commit != d.Commit || d.CriteriaVersion != view.Task.CriteriaVersion ||
		!knownImpact(d.Impact) || strings.TrimSpace(d.ImpactReason) == "" {
		return Candidate{}, false
	}
	return Candidate{Commit: d.Commit, CriteriaVersion: d.CriteriaVersion, Impact: d.Impact, ImpactReason: d.ImpactReason}, true
}
