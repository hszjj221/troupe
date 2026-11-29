package taskproc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type workerSpec struct {
	Spec
	Profile string
}

// Worker is the command's internal entrypoint. The caller owns the write
// side of stdin. EOF tells this supervisor that the caller stopped or died.
func Worker(manifest string) int {
	data, err := os.ReadFile(manifest)
	if err != nil {
		return 1
	}
	var spec workerSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return 1
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	release := make(chan bool, 1)
	disconnect := make(chan struct{})
	go func() {
		var b [1]byte
		_, err := io.ReadFull(os.Stdin, b[:])
		release <- err == nil && b[0] == 1
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(disconnect)
	}()
	select {
	case <-signals:
		return 0
	case ok := <-release:
		if !ok {
			return 0
		}
	}
	result := runScoped(spec, disconnect, signals)
	result.FinishedAt = time.Now()
	if err := publishResult(spec.JournalDir, result); err != nil {
		return 1
	}
	return 0
}

func runScoped(spec workerSpec, disconnect <-chan struct{}, signals <-chan os.Signal) Result {
	result := Result{ExitCode: -1, Stdout: spec.Stdout, Stderr: spec.Stderr}
	stderr, err := os.OpenFile(spec.Stderr, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return result
	}
	defer stderr.Close()
	stdout, err := os.OpenFile(spec.Stdout, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return result
	}
	defer stdout.Close()
	select {
	case <-disconnect:
		result.Canceled = true
		return result
	default:
	}
	if err := createJSON(filepath.Join(spec.JournalDir, "started"), true); err != nil {
		fmt.Fprintln(stderr, err)
		return result
	}
	cmd := exec.Command(sandboxBinary, append([]string{"-p", spec.Profile, spec.Command}, spec.Args...)...)
	cmd.Dir = spec.Dir
	if spec.Stdin != "" {
		input, err := os.Open(spec.Stdin)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return result
		}
		defer input.Close()
		cmd.Stdin = input
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, err)
		return result
	}
	stopTracking := trackElapsed(spec.JournalDir)
	defer stopTracking()
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	select {
	case err := <-finished:
		result.ExitCode = exitCode(err)
		finishGroup(false)
	case <-disconnect:
		result.Canceled = true
		finishGroup(true)
		result.ExitCode = exitCode(<-finished)
	case <-signals:
		result.Canceled = true
		finishGroup(true)
		result.ExitCode = exitCode(<-finished)
	}
	_ = stdout.Sync()
	_ = stderr.Sync()
	return result
}

// The supervisor remains in the command's group until every other group
// member exits. KILL includes the supervisor, so a forced exit leaves the
// started record for recovery even if no result could be written.
func finishGroup(terminate bool) {
	group := os.Getpid()
	if !terminate && !otherGroupMembers(group) {
		return
	}
	_ = syscall.Kill(-group, syscall.SIGTERM)
	deadline := time.Now().Add(stopGrace)
	for otherGroupMembers(group) {
		if !time.Now().Before(deadline) {
			_ = syscall.Kill(-group, syscall.SIGKILL)
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func otherGroupMembers(group int) bool {
	cmd := exec.Command("/bin/ps", "-axo", "pid=,pgid=")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	data, err := cmd.Output()
	if err != nil {
		return true
	}
	id := strconv.Itoa(group)
	for row := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(row)
		if len(fields) == 2 && fields[1] == id && fields[0] != id {
			return true
		}
	}
	return false
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

func createJSON(path string, value any) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(file).Encode(value)
	return errors.Join(err, file.Sync(), file.Close())
}

func trackElapsed(dir string) func() {
	start := time.Now()
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				_ = publishJSON(dir, "elapsed", time.Since(start))
			}
		}
	}()
	return func() { close(done); <-stopped }
}

func publishResult(dir string, result Result) error {
	return publishJSON(dir, "result", result)
}

func publishJSON(dir, name string, value any) error {
	temp := filepath.Join(dir, name+".tmp")
	if err := createJSON(temp, value); err != nil {
		return err
	}
	if err := os.Rename(temp, filepath.Join(dir, name+".json")); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
