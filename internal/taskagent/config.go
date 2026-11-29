package taskagent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hszjj221/troupe/internal/taskcheck"
	"github.com/hszjj221/troupe/internal/taskflow"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Policy       taskflow.Policy
	MaxTime      time.Duration
	MaxDecisions int
}

type projectFile struct {
	Roles struct {
		Leader   string
		Coder    string
		Reviewer string
	}
	Suite struct {
		Packages []string
		Tags     []string
	}
	Budget struct {
		Minutes   int
		Decisions int
	}
}

func LoadProjectConfig(repoRoot string) (Config, error) {
	var file projectFile
	file.Roles.Leader, file.Roles.Coder, file.Roles.Reviewer = "codex", "claude", "codex"
	file.Suite.Packages = []string{"./..."}
	file.Budget.Minutes, file.Budget.Decisions = 30, 12
	path := filepath.Join(repoRoot, "troupe.yaml")
	input, err := os.Open(path)
	if err == nil {
		defer input.Close()
		decoder := yaml.NewDecoder(io.LimitReader(input, 64*1024))
		decoder.KnownFields(true)
		if err := decoder.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("read %s: %w", path, err)
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			return Config{}, errors.New("troupe.yaml must contain a single document")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Config{}, err
	}
	for _, role := range []string{file.Roles.Leader, file.Roles.Coder, file.Roles.Reviewer} {
		if role != "codex" && role != "claude" {
			return Config{}, fmt.Errorf("unsupported provider %q in troupe.yaml", role)
		}
	}
	if file.Budget.Minutes < 1 || file.Budget.Minutes > int((time.Duration(1<<63-1))/time.Minute) || file.Budget.Decisions < 1 {
		return Config{}, errors.New("budgets must be positive and in range")
	}
	policy := taskflow.Policy{Leader: file.Roles.Leader, Coder: file.Roles.Coder, Reviewer: file.Roles.Reviewer, SuitePackages: file.Suite.Packages, Tags: file.Suite.Tags}
	if _, err := taskcheck.Arguments(taskcheck.Input{Check: taskflow.CheckRequest{Kind: "suite", Target: "candidate"}, SuitePackages: policy.SuitePackages, Tags: policy.Tags}); err != nil {
		return Config{}, err
	}
	return Config{Policy: policy, MaxTime: time.Duration(file.Budget.Minutes) * time.Minute, MaxDecisions: file.Budget.Decisions}, nil
}
