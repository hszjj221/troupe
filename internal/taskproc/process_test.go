//go:build darwin

package taskproc

import (
	"context"
	"encoding/json"

	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "__session-probe" {
		var err error
		switch os.Args[2] {
		case "setsid":
			_, err = syscall.Setsid()
		case "setpgid":
			err = syscall.Setpgid(0, 0)
		}
		if errors.Is(err, syscall.EPERM) {
			os.Exit(0)
		}
		os.Exit(19)
	}

	if len(os.Args) == 3 && os.Args[1] == "__step-worker" {
		os.Exit(Worker(os.Args[2]))
	}
	os.Exit(m.Run())
}

func probeSpec(t *testing.T, mode string) (Spec, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, scratch, journal := filepath.Join(root, "work"), filepath.Join(root, "scratch"), filepath.Join(root, "journal")
	for _, path := range []string{dir, scratch, journal} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(root, "outside")
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("testdata/role-probe.sh")
	if err != nil {
		t.Fatal(err)
	}
	return Spec{StepID: "probe", Command: "/bin/sh", Args: []string{script, mode, outside}, Dir: dir, Scratch: scratch, JournalDir: journal, Stdout: filepath.Join(journal, "stdout"), Stderr: filepath.Join(journal, "stderr"), WriteRoots: []string{scratch, dir}}, outside
}

func prepareProbe(t *testing.T, spec Spec) *Prepared {
	t.Helper()
	p, err := Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if err := p.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	return p
}

func TestRoleWriteRoots(t *testing.T) {
	spec, outside := probeSpec(t, "write")
	p := prepareProbe(t, spec)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	got, err := p.Wait(t.Context())
	if err != nil || got.ExitCode != 0 {
		stderr, _ := os.ReadFile(spec.Stderr)
		t.Fatalf("probe: %+v, %v, stderr: %s", got, err, stderr)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("outside: %v", err)
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "allowed")); err != nil {
		t.Fatal(err)
	}
}

func TestPreparedProcessDoesNotWriteBeforeStart(t *testing.T) {
	spec, _ := probeSpec(t, "write")
	p := prepareProbe(t, spec)
	got, err := Observe(p.Identity())
	if err != nil || got.Started || !got.Active || got.Result != nil {
		t.Fatalf("before start: %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(spec.Dir, "allowed")); !os.IsNotExist(err) {
		t.Fatalf("before start: %v", err)
	}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err = Observe(p.Identity())
	if err != nil || got.Active || !got.Started || got.Result == nil || got.Result.ExitCode != 0 {
		t.Fatalf("after exit: %+v, %v", got, err)
	}
}

func TestCancelWaitsForProcessGroup(t *testing.T) {
	spec, _ := probeSpec(t, "wait")
	p := prepareProbe(t, spec)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { _, err := os.Stat(filepath.Join(spec.Dir, "ready")); return err == nil })
	if err := p.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := Observe(p.Identity())
	if err != nil || got.Active {
		t.Fatalf("group after stopping: %+v, %v", got, err)
	}
}

func TestParentExitStopsDescendants(t *testing.T) {
	spec, _ := probeSpec(t, "wait")
	p := prepareProbe(t, spec)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { _, err := os.Stat(filepath.Join(spec.Dir, "ready")); return err == nil })
	// Closing the only copy of the parent's control pipe has the same
	// effect on the worker as the OS closing it on abrupt parent exit.
	if err := p.control.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		got, err := Observe(p.Identity())
		if err != nil {
			t.Fatal(err)
		}
		return !got.Active
	})
	if err := syscall.Kill(-p.Identity().ProcessGroup, 0); err != syscall.ESRCH {
		t.Fatalf("old group exists: %v", err)
	}
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(9 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for process state")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestProcessCannotLeaveOwnedGroup(t *testing.T) {
	for _, call := range []string{"setsid", "setpgid"} {
		t.Run(call, func(t *testing.T) {
			spec, _ := probeSpec(t, "")
			var err error
			spec.Command, err = os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			spec.Args = []string{"__session-probe", call}
			p := prepareProbe(t, spec)
			if err := p.Start(); err != nil {
				t.Fatal(err)
			}
			r, err := p.Wait(t.Context())
			if err != nil || r.ExitCode != 0 {
				t.Fatalf("step changed its process ownership: %+v %v", r, err)
			}
		})
	}
}

func TestActiveRuntimeRemainsAfterForcedExit(t *testing.T) {
	spec, _ := probeSpec(t, "wait")
	p := prepareProbe(t, spec)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	var used time.Duration
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(spec.JournalDir, "elapsed.json"))
		if err == nil && json.Unmarshal(data, &used) == nil && used >= time.Second {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if used < time.Second {
		t.Fatalf("active time was not recorded: %s", used)
	}
	if err := syscall.Kill(-p.Identity().ProcessGroup, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { got, err := Observe(p.Identity()); return err == nil && !got.Active && got.Result == nil })
}
