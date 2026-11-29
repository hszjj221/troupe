package taskflow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	ErrImpactRequired    = errors.New("delivery needs a current impact assessment")
	ErrTargetNotVerified = errors.New("delivery needs a cited, executed, passing regression test")
	ErrSuiteNotVerified  = errors.New("delivery needs a passing required suite")
	ErrReviewRequired    = errors.New("delivery needs a current passing independent review")
)

func DeliveryReady(view View, d Decision) error {
	_, err := DeliveryEvidence(view, d)
	return err
}

// DeliveryEvidence returns the exact records supporting the delivery, including
// the latest required suite and independent review.
func DeliveryEvidence(view View, d Decision) ([]string, error) {
	if d.Action != "deliver" {
		return nil, errors.New("expected a delivery decision")
	}
	if err := ValidateDecision(view, d); err != nil {
		return nil, err
	}
	candidate := *view.Candidate
	if assessed, ok := AssessedCandidate(view, d); ok {
		candidate = assessed
	}

	if candidate.Commit == view.Task.Base {
		return nil, errors.New("delivery requires a changed candidate")
	}
	if candidate.CriteriaVersion != view.Task.CriteriaVersion || !knownImpact(candidate.Impact) || strings.TrimSpace(candidate.ImpactReason) == "" {
		return nil, ErrImpactRequired
	}
	var suite, review *Evidence
	type testKey struct{ pkg, name string }
	targets := map[string]Evidence{}
	latest := map[testKey]string{}
	for i := range view.Evidence {
		e := &view.Evidence[i]
		if e.ID == "" || e.Commit != candidate.Commit || e.CriteriaVersion != candidate.CriteriaVersion {
			continue
		}
		switch e.Kind {
		case "suite":
			suite = e
		case "review":
			review = e
		case "target":
			targets[e.ID] = *e
			latest[testKey{e.Package, e.Test}] = e.ID
		}
	}
	if suite == nil || !suite.Passed || suite.ExitCode != 0 {
		return nil, ErrSuiteNotVerified
	}
	ids := []string{suite.ID}
	for _, id := range d.EvidenceIDs {
		if id == suite.ID || (review != nil && id == review.ID && review.Verdict == "pass") {
			continue
		}
		e, ok := targets[id]
		if !ok || latest[testKey{e.Package, e.Test}] != id || !e.Matched || !e.Passed || e.ExitCode != 0 || e.Package == "" || e.Test == "" {
			return nil, fmt.Errorf("%w: %q", ErrTargetNotVerified, id)
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 1 {
		return nil, ErrTargetNotVerified
	}
	if view.Task.RequiredReview || candidate.Impact != "small" {
		if review == nil || review.Verdict != "pass" {
			return nil, ErrReviewRequired
		}
	}
	if review != nil && review.Verdict == "pass" {
		ids = append(ids, review.ID)
	}
	return ids, nil
}
