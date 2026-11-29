package taskagent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hszjj221/troupe/internal/taskflow"
	"github.com/hszjj221/troupe/internal/taskproc"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "__step-worker" {
		os.Exit(taskproc.Worker(os.Args[2]))
	}
	os.Exit(m.Run())
}

func TestRoleDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	c, err := LoadProjectConfig(dir)
	if err != nil || c.Policy.Leader != "codex" || c.Policy.Coder != "claude" || c.Policy.Reviewer != "codex" || c.MaxDecisions != 12 || c.MaxTime != 30*time.Minute {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	data := "roles:\n  leader: claude\nsuite:\n  packages: [./foo/...]\n  tags: [integration]\nbudget:\n  minutes: 5\n  decisions: 8\n"
	if err := os.WriteFile(filepath.Join(dir, "troupe.yaml"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = LoadProjectConfig(dir)
	if err != nil || c.Policy.Leader != "claude" || c.Policy.Reviewer != "codex" || len(c.Policy.SuitePackages) != 1 || c.MaxTime != 5*time.Minute || c.MaxDecisions != 8 {
		t.Fatalf("overrides: %+v %v", c, err)
	}
}

func TestDecodesBothProviders(t *testing.T) {
	d, err := ReadDecision("codex", taskproc.Result{Stdout: "testdata/codex.jsonl"})
	if err != nil || d.Action != "code" || d.CriteriaVersion != 1 {
		t.Fatalf("Codex: %+v %v", d, err)
	}
	r, err := ReadReview("claude", taskproc.Result{Stdout: "testdata/claude.json"})
	if err != nil || r.Verdict != "changes_requested" || len(r.Findings) != 1 {
		t.Fatalf("Claude: %+v %v", r, err)
	}
}

func TestRejectsIncompleteOrInvalidAgentResults(t *testing.T) {
	for name, body := range map[string]string{
		"no result":        `{"type":"result","subtype":"success"}`,
		"missing findings": `{"type":"result","subtype":"success","structured_output":{"verdict":"pass"}}`,
		"invalid verdict":  `{"type":"result","subtype":"success","structured_output":{"verdict":"approved","findings":[]}}`,
		"unsuccessful":     `{"type":"result","subtype":"error","structured_output":{"verdict":"pass","findings":[]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out")
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadReview("claude", taskproc.Result{Stdout: path}); err == nil {
				t.Fatal("accepted incomplete response")
			}
		})
	}
}

func TestReviewerIsFreshAndReadOnly(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS runner")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "codex")
	dir := filepath.Join(root, "candidate")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"case \"$*\" in *--ephemeral*) ;; *) exit 21;; esac\n" +
		"test -n \"$CODEX_HOME\" || exit 22\n" +
		"test -z \"$(ls -A)\" || exit 23\n" +
		"if (echo mutated > bad) 2>/dev/null; then exit 24; fi\n" +
		"printf '%s\\n' '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"{\\\"verdict\\\":\\\"pass\\\",\\\"findings\\\":[]}\"}}' '{\"type\":\"turn.completed\"}'\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "user_config"))
	a := New()
	homes := map[string]bool{}
	for _, step := range []string{"first", "second"} {
		in := requestFixture(t, step, dir)
		in.View.Task.Policy.Reviewer = "codex"
		in.OnPrepared = func(id taskproc.Identity) error {
			observed, err := taskproc.Observe(id)
			if err != nil || observed.Started {
				t.Fatalf("observed %+v %v", observed, err)
			}
			if homes[in.Scratch] {
				t.Fatal("reused scratch")
			}
			homes[in.Scratch] = true
			return nil
		}
		r, err := a.Review(t.Context(), in)
		if err != nil || r.Verdict != "pass" {
			t.Fatalf("review: %+v %v", r, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "bad")); !os.IsNotExist(err) {
		t.Fatalf("review wrote: %v", err)
	}
}

func requestFixture(t *testing.T, id, dir string) Request {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scratch, journal := filepath.Join(root, "scratch"), filepath.Join(root, "journal")
	for _, path := range []string{scratch, journal} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return Request{View: taskflow.View{Task: taskflow.Task{Goal: "Fix a Go task", CriteriaVersion: 1}, Candidate: &taskflow.Candidate{Commit: strings.Repeat("a", 40), CriteriaVersion: 1}},
		StepID: id, Dir: dir, Scratch: scratch, JournalDir: journal, OnPrepared: func(taskproc.Identity) error { return nil }}
}

func TestLargeRolePromptReachesProvider(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS runner")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	script := "#!/bin/sh\nsize=$(/usr/bin/wc -c)\n[ \"$size\" -gt 1200000 ] || exit 47\nprintf '%s\\n' '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"{\\\"verdict\\\":\\\"pass\\\",\\\"findings\\\":[]}\"}}' '{\"type\":\"turn.completed\"}'\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "config"))
	in := requestFixture(t, "long", t.TempDir())
	in.View.Task.Policy.Reviewer = "codex"
	in.View.Task.Notes = []string{strings.Repeat("a", 1300000)}
	r, err := New().Review(t.Context(), in)
	if err != nil || r.Verdict != "pass" {
		t.Fatalf("did not deliver large prompt: %+v %v", r, err)
	}
}
