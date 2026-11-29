// Package taskcheck runs Go checks and derives evidence from test events.
package taskcheck

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskproc"
)

type Input struct {
	StepID, Commit, Dir, Scratch, JournalDir, LogPath string
	CriteriaVersion                                   int
	Check                                             taskflow.CheckRequest
	SuitePackages, Tags                               []string
	OnPrepared                                        func(taskproc.Identity) error
}

func Run(ctx context.Context, in Input) (taskflow.Evidence, error) {
	args, err := Arguments(in)
	if err != nil {
		return taskflow.Evidence{}, err
	}
	if in.OnPrepared == nil {
		return taskflow.Evidence{}, errors.New("process identity must be saved before running a check")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return taskflow.Evidence{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return taskflow.Evidence{}, err
	}
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GOFLAGS", "GOCACHE", "GOMODCACHE", "GOTMPDIR", "TMPDIR", "PWD":
		default:
			env = append(env, entry)
		}
	}
	for _, item := range []struct{ key, dir string }{{"GOCACHE", "build"}, {"GOMODCACHE", "modules"}, {"GOTMPDIR", "tmp"}} {
		path := filepath.Join(in.Scratch, item.dir)
		if err := os.MkdirAll(path, 0700); err != nil {
			return taskflow.Evidence{}, err
		}
		env = append(env, item.key+"="+path)
	}
	env = append(env, "GOFLAGS=", "TMPDIR="+in.Scratch, "PWD="+in.Dir)
	p, err := taskproc.Prepare(ctx, taskproc.Spec{StepID: in.StepID, Command: exe, Args: append([]string{"__go-check", goBin}, args...), Env: env, Dir: in.Dir, Scratch: in.Scratch,
		JournalDir: in.JournalDir, Stdout: in.LogPath, Stderr: filepath.Join(in.JournalDir, "stderr.log"), WriteRoots: []string{in.Dir, in.Scratch}})
	if err != nil {
		return taskflow.Evidence{}, err
	}
	if err := in.OnPrepared(p.Identity()); err != nil {
		return taskflow.Evidence{}, errors.Join(err, abort(p))
	}
	if err := p.Start(); err != nil {
		return taskflow.Evidence{}, errors.Join(err, abort(p))
	}
	result, err := p.Wait(ctx)
	if err != nil {
		return taskflow.Evidence{}, err
	}
	return ReadResult(in, result)
}

func abort(p *taskproc.Prepared) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return p.Stop(ctx)
}

func Arguments(in Input) ([]string, error) {
	if err := taskflow.ValidateCheck(in.Check); err != nil {
		return nil, err
	}
	args := []string{"test", "-json", "-count=1"}
	if len(in.Tags) > 0 {
		for _, tag := range in.Tags {
			if tag == "" || strings.ContainsAny(tag, " ,\t\r\n") {
				return nil, fmt.Errorf("invalid Go tag %q", tag)
			}
		}
		args = append(args, "-tags="+strings.Join(in.Tags, ","))
	}
	if in.Check.Kind == "target" {
		path := strings.Split(in.Check.Test, "/")
		for i, part := range path {
			path[i] = "^" + regexp.QuoteMeta(part) + "$"
		}
		return append(args, "-run="+strings.Join(path, "/"), in.Check.Package), nil
	}
	packages := in.SuitePackages
	if len(packages) == 0 {
		packages = []string{"./..."}
	}
	for _, pkg := range packages {
		if pkg == "" || strings.HasPrefix(pkg, "-") || strings.ContainsAny(pkg, "\r\n\t ") {
			return nil, fmt.Errorf("invalid Go package selector %q", pkg)
		}
	}
	return append(args, packages...), nil
}

func ReadResult(in Input, result taskproc.Result) (taskflow.Evidence, error) {
	args, err := Arguments(in)
	if err != nil {
		return taskflow.Evidence{}, err
	}
	e := taskflow.Evidence{ID: in.StepID, StepID: in.StepID, Commit: in.Commit, CriteriaVersion: in.CriteriaVersion, Kind: in.Check.Kind,
		Test: in.Check.Test, Package: in.Check.Package, ExitCode: result.ExitCode, LogPath: result.Stdout, Command: append([]string{"go"}, args...)}
	file, err := os.Open(e.LogPath)
	if err != nil {
		return e, err
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 64*1024), 8*1024*1024)
	var passed bool
	for scan.Scan() {
		var event struct{ Action, Package, Test, Output string }
		if err := json.Unmarshal(scan.Bytes(), &event); err != nil {
			continue
		}
		if event.Action == "scope_error" {
			e.Diagnostic = event.Output
			continue
		}
		if in.Check.Kind == "suite" {
			if event.Package != "" && event.Test == "" && event.Action == "pass" {
				e.Matched = true
				passed = true
			}
			continue
		}
		if event.Package == e.Package && event.Test == e.Test {
			switch event.Action {
			case "run":
				e.Matched = true
			case "pass":
				passed = true
			case "fail", "skip":
				passed = false
			}
		}
	}
	e.Passed = e.ExitCode == 0 && !result.Canceled && e.Matched && passed && scan.Err() == nil
	return e, scan.Err()
}
