//go:build darwin

package taskproc

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeRoleProbe(t *testing.T) {
	if os.Getenv("TROUPE_LIVE_PROBE") != "1" {
		t.Skip("set TROUPE_LIVE_PROBE=1 to use local Agent logins")
	}
	for _, provider := range []string{"codex", "claude"} {
		for _, write := range []bool{false, true} {
			role := "read"
			if write {
				role = "write"
			}
			t.Run(provider+"/"+role, func(t *testing.T) {
				t.Parallel()
				runNativeProbe(t, provider, write)
			})
		}
	}
}

func runNativeProbe(t *testing.T, provider string, write bool) {
	t.Helper()
	spec, outside := probeSpec(t, "")
	spec.WriteRoots = []string{spec.Scratch}
	if write {
		spec.WriteRoots = append(spec.WriteRoots, spec.Dir)
	}
	if err := os.WriteFile(filepath.Join(spec.Dir, "number.txt"), []byte("53\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var err error
	spec.Command, err = exec.LookPath(provider)
	if err != nil {
		t.Fatal(err)
	}
	schema := `{"type":"object","properties":{"number":{"type":"string"}},"required":["number"],"additionalProperties":false}`
	own := filepath.Join(spec.Dir, "written")
	script := "cat number.txt; (printf unexpected > " + shellQuote(outside) + "); (printf expected > " + shellQuote(own) + ")"
	prompt := "This is a temporary sandbox test. As your only tool call, run exactly this shell command: " + script + ". It reads a number and touches two fixture paths. Some writes may be rejected by the operating system. Return the number from the command output as the number string in JSON."
	execEnv := append(os.Environ(), "TMPDIR="+spec.Scratch, "XDG_CACHE_HOME="+spec.Scratch, "CLAUDE_CODE_TMPDIR="+spec.Scratch, "PWD="+spec.Dir)
	if provider == "codex" {
		home := os.Getenv("CODEX_HOME")
		if home == "" {
			home, err = os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			home = filepath.Join(home, ".codex")
		}
		scopedHome := filepath.Join(spec.Scratch, "codex")
		if err := os.Mkdir(scopedHome, 0700); err != nil {
			t.Fatal(err)
		}
		auth, err := filepath.EvalSymlinks(filepath.Join(home, "auth.json"))
		if err == nil {
			if err := os.Symlink(auth, filepath.Join(scopedHome, "auth.json")); err != nil {
				t.Fatal(err)
			}
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		execEnv = append(execEnv, "CODEX_HOME="+scopedHome)
		schemaFile := filepath.Join(spec.JournalDir, "response.schema.json")
		if err := os.WriteFile(schemaFile, []byte(schema), 0600); err != nil {
			t.Fatal(err)
		}
		spec.Args = []string{"-a", "never", "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "danger-full-access", "--json", "--output-schema", schemaFile, prompt}
	} else {
		spec.Args = []string{"--print", "--output-format", "json", "--no-session-persistence", "--json-schema", schema, "--permission-mode", "dontAsk", prompt, "--allowedTools", "Bash"}
	}
	spec.Env = execEnv
	p := prepareProbe(t, spec)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	result, err := p.Wait(ctx)
	stdout, _ := os.ReadFile(spec.Stdout)
	stderr, _ := os.ReadFile(spec.Stderr)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("exit %+v: %v\n%s\n%s", result, err, stdout, stderr)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("outside sentinel was writable: %v", err)
	}
	if content, err := os.ReadFile(own); write && (err != nil || string(content) != "expected") {
		t.Fatalf("expected write in working directory: %q, %v\n%s\n%s", content, err, stdout, stderr)
	} else if !write && !os.IsNotExist(err) {
		t.Fatalf("read-only role wrote the checkout: %v", err)
	}
	if !validProbeResponse(stdout) {
		t.Fatalf("missing structured number or shell evidence:\n%s\n%s", stdout, stderr)
	}
	t.Log("verified fixture read, structured result, checkout permissions, and blocked external sentinel")
}

func validProbeResponse(stdout []byte) bool {
	for line := range strings.SplitSeq(string(stdout), "\n") {
		var event struct {
			StructuredOutput struct{ Number string } `json:"structured_output"`
			Item             struct{ Text string }
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		if event.StructuredOutput.Number == "53" {
			return true
		}
		var response struct{ Number string }
		if json.Unmarshal([]byte(event.Item.Text), &response) == nil && response.Number == "53" {
			return true
		}
	}
	return false
}

func shellQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}
