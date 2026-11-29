//go:build darwin

package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskservice"
)

var buildBinary = sync.OnceValues(func() (string, error) {
	temp, err := os.MkdirTemp("/tmp", "troupe-build-")
	if err != nil {
		return "", err
	}
	binary := filepath.Join(temp, "troupe")
	cmd := exec.Command("go", "build", "-o", binary, "./cmd/troupe-v0")
	cmd.Dir = ".."
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build: %w: %s", err, out)
	}
	return binary, nil
})

func TestMain(m *testing.M) {
	status := m.Run()
	if binary, err := buildBinary(); err == nil {
		os.RemoveAll(filepath.Dir(binary))
	}
	os.Exit(status)
}

type fixture struct {
	t              *testing.T
	bin, dir, repo string
	env            []string
}

func newFixture(t *testing.T, mode string) fixture {
	t.Helper()
	binary, err := buildBinary()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "troupe-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{t: t, bin: binary, dir: dir, repo: filepath.Join(dir, "repo")}
	t.Cleanup(func() { f.stopDaemon(syscall.SIGTERM); os.RemoveAll(dir) })
	if err := os.Mkdir(f.repo, 0700); err != nil {
		t.Fatal(err)
	}
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"codex", "claude"} {
		script := "#!/bin/sh\nTROUPE_TEST_PROVIDER=" + provider + " exec \"$TROUPE_TEST_EXE\" -test.run '^TestProviderHelper$' -- \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, provider), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TROUPE_STATE_DIR="+f.state(), "TROUPE_TEST_EXE="+helper, "TROUPE_TEST_MODE="+mode)
	for n, data := range map[string]string{"go.mod": "module example.org/fixture\n\ngo 1.25\n", "fix.go": "package fixture\nconst Value=12\n",
		"fix_test.go": "package fixture\nimport \"testing\"\nfunc TestRegression(t *testing.T){if Value!=42{t.Fatal(Value)}}\n"} {
		if err := os.WriteFile(filepath.Join(f.repo, n), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c := exec.Command("/bin/sh", "-c", "git init -q && git add . && git -c user.name=Troupe -c user.email=troupe@example.test commit -qm base")
	c.Dir = f.repo
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git: %v %s", err, out)
	}
	return f
}

func (f fixture) state() string { return filepath.Join(f.dir, "state") }

func (f fixture) cli(args ...string) taskflow.View {
	f.t.Helper()
	cmd := exec.Command(f.bin, args...)
	cmd.Dir, cmd.Env = f.repo, f.env
	b, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("troupe %v: %v %s", args, err, b)
	}
	var v taskflow.View
	if err := json.Unmarshal(b, &v); err != nil {
		f.t.Fatalf("troupe %v: %v %s", args, err, b)
	}
	return v
}

func (f fixture) stopDaemon(signal syscall.Signal) {
	raw, err := os.ReadFile(filepath.Join(f.state(), "daemon.pid"))
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		f.t.Errorf("invalid daemon PID %q", raw)
		return
	}
	if err := syscall.Kill(pid, signal); err != nil && err != syscall.ESRCH {
		f.t.Error(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	f.t.Errorf("daemon %d did not exit", pid)
}

func (f fixture) wait(id string, ready func(taskflow.View) bool) taskflow.View {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 55*time.Second)
	defer cancel()
	c, err := taskservice.Dial(ctx, filepath.Join(f.state(), "control.sock"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer c.Close()
	var latest taskflow.View
	for ctx.Err() == nil {
		latest, err = c.Status(ctx, id)
		if err == nil && ready(latest) {
			return latest
		}
		time.Sleep(70 * time.Millisecond)
	}
	f.t.Fatalf("task did not reach expected state: %+v, error %v", latest, err)
	return latest
}

func TestBackgroundTaskOutlivesStartClient(t *testing.T) {
	f := newFixture(t, "delivery")
	start := f.cli("start", "--json", "Set Value to 42 and verify the regression")
	v := f.wait(start.Task.ID, func(v taskflow.View) bool {
		return v.Task.State == taskflow.Delivered || v.Task.State == taskflow.Blocked
	})
	if v.Task.State != taskflow.Delivered || len(v.Deliveries) != 1 || len(v.Deliveries[0].EvidenceIDs) != 2 {
		t.Fatalf("background delivery: %+v", v)
	}
	if source, err := os.ReadFile(filepath.Join(f.repo, "fix.go")); err != nil || !strings.Contains(string(source), "Value=12") {
		t.Fatalf("source checkout modified: %s %v", source, err)
	}
	assertScratchRemoved(t, v)

}

func TestWaitingAndResumeUseSameTask(t *testing.T) {
	f := newFixture(t, "reply")
	started := f.cli("start", "--json", "Set Value after asking which case")
	id := started.Task.ID
	v := f.wait(id, func(v taskflow.View) bool { return v.Task.State == taskflow.WaitingUser })
	if v.Task.StateReason != "Which value is expected?" {
		t.Fatalf("question: %+v", v.Task)
	}
	f.cli("reply", "--json", id, "Use 42")
	v = f.wait(id, func(v taskflow.View) bool {
		return v.Task.State == taskflow.Delivered || v.Task.State == taskflow.Blocked
	})
	if v.Task.ID != id || v.Task.State != taskflow.Delivered || v.Task.CriteriaVersion != 2 || v.Deliveries[0].CriteriaVersion != 2 {
		t.Fatalf("revised task: %+v", v)
	}
	original := v.Deliveries[0]
	f.cli("reply", "--json", id, "Confirm the same expected value against the revised requirement")
	v = f.wait(id, func(v taskflow.View) bool {
		return v.Task.State == taskflow.Delivered || v.Task.State == taskflow.Blocked
	})
	if v.Task.State != taskflow.Delivered || len(v.Deliveries) != 2 || v.Deliveries[0].Commit != original.Commit ||
		v.Deliveries[0].CriteriaVersion != 2 || v.Deliveries[1].CriteriaVersion != 3 {
		t.Fatalf("delivery history across correction: %+v", v)
	}

}

func TestDaemonRestartReconcilesOldWriter(t *testing.T) {
	f := newFixture(t, "crash")
	t.Setenv("TROUPE_STATE_DIR", f.state())
	started := f.cli("start", "--json", "Preserve in-progress writes")
	id := started.Task.ID
	v := f.wait(id, func(v taskflow.View) bool {
		_, err := os.Stat(filepath.Join(v.Task.Worktree, "writing"))
		return v.Task.State == taskflow.Running && err == nil
	})
	var group int
	for _, st := range v.Steps {
		if st.Kind == "code" && st.Identity != nil {
			group = st.Identity.ProcessGroup
		}
	}
	if group == 0 {
		t.Fatal("missing persisted writer identity")
	}
	f.stopDaemon(syscall.SIGKILL)
	f.cli("status", "--json", id)
	v = f.wait(id, func(v taskflow.View) bool { return v.Task.State == taskflow.WaitingUser })
	if err := syscall.Kill(-group, 0); err != syscall.ESRCH {
		t.Fatalf("old writer still active: %v", err)
	}
	if v.Candidate == nil {
		t.Fatal("partial work not preserved")
	}
	var calls int
	for _, st := range v.Steps {
		if st.Kind == "code" {
			calls++
		}
	}
	if calls != 1 {
		t.Fatalf("unknown write executed %d times", calls)
	}
	if _, err := os.Stat(filepath.Join(v.Task.Worktree, "writing")); err != nil {
		t.Fatal(err)
	}
	assertScratchRemoved(t, v)

}

func assertScratchRemoved(t *testing.T, v taskflow.View) {
	t.Helper()
	for _, st := range v.Steps {
		if st.Identity == nil {
			continue
		}
		dir := filepath.Dir(st.Identity.JournalDir)
		if _, err := os.Stat(filepath.Join(dir, "scratch")); !os.IsNotExist(err) {
			t.Fatalf("scratch left after %s step: %v", st.Kind, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "checkout")); !os.IsNotExist(err) {
			t.Fatalf("checkout left after %s step: %v", st.Kind, err)
		}
	}
}

func TestGracefulRestartResumesInterruptedLeader(t *testing.T) {
	f := newFixture(t, "graceful")
	started := f.cli("start", "--json", "Recover the Leader after shutdown")
	id := started.Task.ID
	f.wait(id, func(v taskflow.View) bool {
		if len(v.Steps) == 0 || v.Task.State != taskflow.Running {
			return false
		}
		step := v.Steps[len(v.Steps)-1]
		if step.Kind != "lead" || step.Identity == nil {
			return false
		}
		marker := filepath.Join(filepath.Dir(step.Identity.JournalDir), "scratch", "leader-active")
		_, err := os.Stat(marker)
		return err == nil
	})
	f.stopDaemon(syscall.SIGTERM)
	f.cli("status", "--json", id)
	v := f.wait(id, func(v taskflow.View) bool {
		return v.Task.State == taskflow.WaitingUser || v.Task.State == taskflow.Blocked
	})
	if v.Task.State != taskflow.WaitingUser || v.Task.StateReason != "Leader recovered" {
		t.Fatalf("task after graceful restart: %+v", v)
	}
	assertScratchRemoved(t, v)
}

func TestProviderHelper(t *testing.T) {
	provider := os.Getenv("TROUPE_TEST_PROVIDER")
	if provider == "" {
		return
	}
	rawPrompt, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(rawPrompt)
	_, raw, found := strings.Cut(prompt, "Troupe task record as JSON:\n")
	if !found {
		t.Fatal("prompt missing record")
	}
	var r struct {
		Task      taskflow.Task
		Candidate *taskflow.Candidate
		Steps     []taskflow.Step
		Evidence  []taskflow.Evidence
	}
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	if provider == "claude" {
		if os.Getenv("TROUPE_TEST_MODE") == "crash" {
			child := exec.Command("/bin/sh", "-c", "trap '' TERM; exec /bin/sleep 120")
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("writing", []byte("first writer"), 0600); err != nil {
				t.Fatal(err)
			}
			_ = child.Wait()
			os.Exit(1)
		}
		if err := os.WriteFile("fix.go", []byte("package fixture\nconst Value=42\n"), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Print(`{"type":"result","subtype":"success","structured_output":{"summary":"fixed the regression"}}`)
		os.Exit(0)
	}
	if os.Getenv("TROUPE_TEST_MODE") == "graceful" {
		interrupted := false
		for _, st := range r.Steps {
			if st.Kind == "lead" && st.Status == taskflow.Interrupted {
				interrupted = true
			}
		}
		if !interrupted {
			if err := os.WriteFile(filepath.Join(os.Getenv("TMPDIR"), "leader-active"), []byte("running"), 0600); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Minute)
			os.Exit(1)
		}
	}
	d := taskflow.Decision{CriteriaVersion: r.Task.CriteriaVersion, Reason: "progress fixture"}
	switch {
	case os.Getenv("TROUPE_TEST_MODE") == "graceful":
		d.Action, d.Instruction = "ask", "Leader recovered"
	case os.Getenv("TROUPE_TEST_MODE") == "reply" && r.Task.CriteriaVersion == 1:
		d.Action, d.Instruction = "ask", "Which value is expected?"
	case os.Getenv("TROUPE_TEST_MODE") == "crash" && r.Candidate != nil:
		d.Action, d.Instruction = "ask", "Recovered available changes. What next?"
	case r.Candidate == nil:
		d.Action, d.Instruction = "code", "Set Value to 42"
	default:
		d.Commit = r.Candidate.Commit
		var current []taskflow.Evidence
		for _, ev := range r.Evidence {
			if ev.Commit == d.Commit && ev.CriteriaVersion == d.CriteriaVersion {
				current = append(current, ev)
			}
		}
		switch len(current) {
		case 0:
			d.Action = "check"
			d.Check = &taskflow.CheckRequest{Kind: "target", Target: "candidate", Package: "example.org/fixture", Test: "TestRegression"}
		case 1:
			d.Action = "check"
			d.Check = &taskflow.CheckRequest{Kind: "suite", Target: "candidate"}
		default:
			d.Action, d.Impact, d.ImpactReason = "deliver", "small", "limited fixture"
			d.EvidenceIDs = []string{current[0].ID}
		}
	}
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":%s}}\n", strconv.Quote(string(data)))
	fmt.Println(`{"type":"turn.completed"}`)
	os.Exit(0)
}
