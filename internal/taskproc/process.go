// Package taskproc runs a command after its owning step has been persisted.
package taskproc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

var ErrIsolationUnavailable = errors.New("process isolation unavailable")

const (
	stopGrace   = 3 * time.Second
	stopTimeout = 8 * time.Second
)

type Spec struct {
	StepID, Command, Dir, Scratch, JournalDir, Stdout, Stderr string
	Args, WriteRoots                                          []string
	Env                                                       []string `json:"-"`
	Stdin                                                     string
}

type Identity struct {
	StepID, JournalDir string
	ProcessGroup       int
}

type Result struct {
	ExitCode       int
	Canceled       bool
	Stdout, Stderr string
	FinishedAt     time.Time
}

type Observation struct {
	Active, Started bool
	Result          *Result
	Elapsed         time.Duration
}

type Prepared struct {
	id      Identity
	control *os.File
	done    chan struct{}
	mu      sync.Mutex
	started bool
}

func Prepare(ctx context.Context, in Spec) (*Prepared, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spec, err := normalize(in)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	profile, err := sandboxProfile(ctx, spec.WriteRoots)
	if err != nil {
		return nil, err
	}
	manifest := filepath.Join(spec.JournalDir, "spec.json")
	if err := createJSON(manifest, workerSpec{Spec: spec, Profile: profile}); err != nil {
		return nil, err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer read.Close()
	cmd := exec.Command(exe, "__step-worker", manifest)
	cmd.Stdin = read
	cmd.Env = spec.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		write.Close()
		return nil, err
	}
	p := &Prepared{id: Identity{StepID: spec.StepID, JournalDir: spec.JournalDir, ProcessGroup: cmd.Process.Pid}, control: write, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		p.closeControl()
		close(p.done)
	}()
	return p, nil
}

func normalize(spec Spec) (Spec, error) {
	if spec.StepID == "" || spec.Command == "" {
		return Spec{}, errors.New("step ID and command are required")
	}
	for _, item := range []*string{&spec.Dir, &spec.Scratch, &spec.JournalDir} {
		if !filepath.IsAbs(*item) {
			return Spec{}, fmt.Errorf("expected absolute directory: %q", *item)
		}
		path, err := filepath.EvalSymlinks(*item)
		if err != nil {
			return Spec{}, err
		}
		*item = path
	}
	spec.WriteRoots = append([]string(nil), spec.WriteRoots...)
	for i, root := range spec.WriteRoots {
		if !filepath.IsAbs(root) {
			return Spec{}, fmt.Errorf("expected absolute write root: %q", root)
		}
		path, err := filepath.EvalSymlinks(root)
		if err != nil {
			return Spec{}, err
		}
		if path == "/" || contains(path, spec.JournalDir) {
			return Spec{}, fmt.Errorf("%w: writable root contains the step journal", ErrIsolationUnavailable)
		}
		spec.WriteRoots[i] = path
	}
	for _, item := range []*string{&spec.Stdout, &spec.Stderr} {
		if !filepath.IsAbs(*item) {
			return Spec{}, fmt.Errorf("expected absolute log path: %q", *item)
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(*item))
		if err != nil {
			return Spec{}, err
		}
		*item = filepath.Join(parent, filepath.Base(*item))
		for _, root := range spec.WriteRoots {
			if contains(root, *item) {
				return Spec{}, fmt.Errorf("%w: log is inside a writable root", ErrIsolationUnavailable)
			}
		}
	}
	if spec.Stdin != "" {
		if !filepath.IsAbs(spec.Stdin) {
			return Spec{}, errors.New("stdin must be an absolute file path")
		}
		path, err := filepath.EvalSymlinks(spec.Stdin)
		if err != nil {
			return Spec{}, err
		}
		for _, root := range spec.WriteRoots {
			if contains(root, path) {
				return Spec{}, fmt.Errorf("%w: stdin is inside a writable root", ErrIsolationUnavailable)
			}
		}
		spec.Stdin = path
	}
	if spec.Stdout == spec.Stderr {
		return Spec{}, errors.New("stdout and stderr must use separate files")
	}
	return spec, nil
}

func contains(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

func (p *Prepared) Identity() Identity { return p.id }

func (p *Prepared) Start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return errors.New("step already released")
	}
	if p.control == nil {
		return errors.New("step supervisor is closed")
	}
	if _, err := p.control.Write([]byte{1}); err != nil {
		return err
	}
	p.started = true
	return nil
}

func (p *Prepared) closeControl() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.control != nil {
		_ = p.control.Close()
		p.control = nil
	}
}

func (p *Prepared) Wait(ctx context.Context) (Result, error) {
	select {
	case <-ctx.Done():
		cleanup, cancel := context.WithTimeout(context.Background(), stopTimeout)
		defer cancel()
		return Result{}, errors.Join(ctx.Err(), p.Stop(cleanup))
	case <-p.done:
	}
	obs, err := Observe(p.id)
	if err != nil {
		return Result{}, err
	}
	if obs.Active {
		cleanup, cancel := context.WithTimeout(context.Background(), stopTimeout)
		defer cancel()
		if err := p.Stop(cleanup); err != nil {
			return Result{}, err
		}
		obs, err = Observe(p.id)
		if err != nil {
			return Result{}, err
		}
	}
	if obs.Result == nil {
		return Result{}, errors.New("step supervisor exited without a result")
	}
	return *obs.Result, nil
}

func (p *Prepared) Stop(ctx context.Context) error {
	p.closeControl()
	grace := time.NewTimer(stopGrace + 500*time.Millisecond)
	defer grace.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		active, err := groupActive(p.id.ProcessGroup)
		if err != nil || !active {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-grace.C:
			err := syscall.Kill(-p.id.ProcessGroup, syscall.SIGKILL)
			if err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
		case <-tick.C:
		}
	}
}

func groupActive(group int) (bool, error) {
	if group <= 1 {
		return false, errors.New("invalid step process group")
	}
	err := syscall.Kill(-group, 0)
	switch {
	case err == nil, errors.Is(err, syscall.EPERM):
		return true, nil
	case errors.Is(err, syscall.ESRCH):
		return false, nil
	default:
		return false, err
	}
}

func Observe(id Identity) (Observation, error) {
	active, err := groupActive(id.ProcessGroup)
	if err != nil {
		return Observation{}, err
	}
	observation := Observation{Active: active}
	_, err = os.Stat(filepath.Join(id.JournalDir, "started"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Observation{}, err
	}
	observation.Started = err == nil
	checkpoint, err := os.ReadFile(filepath.Join(id.JournalDir, "elapsed.json"))
	if err == nil {
		if err := json.Unmarshal(checkpoint, &observation.Elapsed); err != nil {
			return Observation{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Observation{}, err
	}
	data, err := os.ReadFile(filepath.Join(id.JournalDir, "result.json"))
	if errors.Is(err, os.ErrNotExist) {
		return observation, nil
	}
	if err != nil {
		return Observation{}, err
	}
	var result Result
	if err := json.Unmarshal(data, &result); err != nil {
		return Observation{}, err
	}
	observation.Result = &result
	return observation, nil
}
