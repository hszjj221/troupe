package taskagent

import (
	"encoding/json"
	"errors"
	"io"
)

func claudeCommand(in Request, role string, schema []byte, prompt string, env []string) ([]string, []string) {
	tools := "Bash,Read,Glob,Grep"
	if role == "coder" {
		tools += ",Edit,Write"
	}
	env = append(env, "CLAUDE_CODE_TMPDIR="+in.Scratch)
	return []string{"--print", "--output-format", "json", "--no-session-persistence", "--json-schema", string(schema), "--permission-mode", "dontAsk",
		"--setting-sources", "user", "--strict-mcp-config", "--disable-slash-commands", "--tools", tools, "--allowedTools", tools, "--", prompt}, env
}

func claudeOutput(r io.Reader) ([]byte, error) {
	var response struct {
		Type, Subtype string
		IsError       bool            `json:"is_error"`
		Structured    json.RawMessage `json:"structured_output"`
	}
	if err := json.NewDecoder(r).Decode(&response); err != nil {
		return nil, err
	}
	if response.Type != "result" || response.Subtype != "success" || response.IsError || len(response.Structured) == 0 || string(response.Structured) == "null" {
		return nil, errors.New("Claude did not finish with a successful structured result")
	}
	return response.Structured, nil
}
