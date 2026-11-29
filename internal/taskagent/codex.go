package taskagent

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

func codexCommand(in Request, schema []byte, prompt string, env []string) ([]string, []string, error) {
	source := os.Getenv("CODEX_HOME")
	if source == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, err
		}
		source = filepath.Join(home, ".codex")
	}
	home := filepath.Join(in.Scratch, "codex")
	if err := os.Mkdir(home, 0700); err != nil {
		return nil, nil, err
	}
	auth, err := filepath.EvalSymlinks(filepath.Join(source, "auth.json"))
	if err == nil {
		if err := os.Symlink(auth, filepath.Join(home, "auth.json")); err != nil {
			return nil, nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	schemaPath := filepath.Join(in.JournalDir, "response.schema.json")
	if err := os.WriteFile(schemaPath, schema, 0600); err != nil {
		return nil, nil, err
	}
	env = append(env, "CODEX_HOME="+home)
	// The enclosing macOS sandbox controls writes for every provider.
	args := []string{"-a", "never", "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "danger-full-access", "--json", "--output-schema", schemaPath, prompt}
	return args, env, nil
}

func codexOutput(r io.Reader) ([]byte, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var final string
	var finished bool
	for scanner.Scan() {
		var event struct {
			Type string
			Item struct{ Type, Text string }
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		switch event.Type {
		case "turn.started":
			final, finished = "", false
		case "item.completed":
			if event.Item.Type == "agent_message" {
				final = event.Item.Text
			}
		case "turn.completed":
			finished = true
		case "turn.failed":
			finished = false
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !finished || final == "" {
		return nil, errors.New("Codex did not finish a turn with a final response")
	}
	return []byte(final), nil
}
