//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package clirunner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func script(t *testing.T, root, body string) string {
	t.Helper()
	path := filepath.Join(root, "fake-cli")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSubprocessPromptModelWorkspaceAndFlags(t *testing.T) {
	for _, provider := range []string{"claude-cli", "codex-cli"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			payload := `{"type":"result","result":"ok"}`
			if provider == "codex-cli" {
				payload = "{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"ok\"}}\n{\"type\":\"turn.completed\"}"
			}
			command := script(t, root, "pwd > cwd\nprintf '%s\\n' \"$@\" > args\ncat > prompt\ncat <<'PAYLOAD'\n"+payload+"\nPAYLOAD\n")
			runner := Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"test": {Provider: provider, Command: command, Model: "default-model"}}}}
			out, err := runner.RunAgent(context.Background(), workflows.AgentRequest{AgentID: "test", Model: "chosen-model", Prompt: "hello\nworld"})
			if err != nil || out["text"] != "ok" {
				t.Fatalf("%+v %v", out, err)
			}
			data, _ := os.ReadFile(filepath.Join(root, "prompt"))
			if string(data) != "hello\nworld" {
				t.Fatalf("wrong prompt %q", data)
			}
			data, _ = os.ReadFile(filepath.Join(root, "cwd"))
			// macOS temporary roots may use /var while pwd returns /private/var.
			physicalRoot, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(data)) != physicalRoot {
				t.Fatalf("wrong cwd %q", data)
			}
			data, _ = os.ReadFile(filepath.Join(root, "args"))
			args := string(data)
			if !strings.Contains(args, "chosen-model") || strings.Contains(args, "dangerously") {
				t.Fatalf("bad flags %q", args)
			}
			if provider == "codex-cli" && !strings.Contains(args, "read-only") {
				t.Fatalf("missing sandbox: %s", args)
			}
			if provider == "claude-cli" && !strings.Contains(args, "dontAsk") {
				t.Fatalf("missing permission mode: %s", args)
			}
		})
	}
}

func TestSubprocessCancellationAndNonzeroExit(t *testing.T) {
	root := t.TempDir()
	command := script(t, root, "cat >/dev/null\nsleep 30 &\nwait\n")
	runner := Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"test": {Provider: "claude", Command: command}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := runner.RunAgent(ctx, workflows.AgentRequest{AgentID: "test", Prompt: "test"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline: %v", err)
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("subprocess descendants kept output pipes alive")
	}
	script(t, root, "cat >/dev/null\necho '{\"type\":\"result\",\"result\":\"partial\"}'\nexit 1\n")
	if _, err := runner.RunAgent(context.Background(), workflows.AgentRequest{AgentID: "test", Prompt: "test"}); err == nil {
		t.Fatal("accepted nonzero exit with partial output")
	}
}

func TestClaudeCLIOriginalStructuredAttemptBudget(t *testing.T) {
	root := t.TempDir()
	command := script(t, root, `if [ "$1" = --version ]; then printf 'claude fixture\n'; exit 0; fi
test "$MAX_STRUCTURED_OUTPUT_RETRIES" = 1 || exit 98
printf '%s\n' "$@" > args
cat >/dev/null
printf '%s\n' '{"type":"result","subtype":"success","result":"","structured_output":{"approved":true}}'
`)
	runner := Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"test": {Provider: "claude-cli", Command: command}}}}
	out, err := runner.RunAgent(t.Context(), workflows.AgentRequest{AgentID: "test", Prompt: "Inspect and format the verdict.", Output: &workflows.AgentOutputContract{Format: "json", RepairAttempts: 0, Schema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"approved"}, "properties": map[string]any{"approved": map[string]any{"type": "boolean"}}}}})
	structured, _ := out["structured"].(map[string]any)
	if err != nil || structured["approved"] != true {
		t.Fatal("CLI did not retain its original formatting attempt", out, err)
	}
	args, err := os.ReadFile(filepath.Join(root, "args"))
	if err != nil || !strings.Contains(string(args), "--json-schema") {
		t.Fatal("CLI schema flag missing", string(args), err)
	}
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	var settings string
	for i, arg := range lines {
		if arg == "--settings" && i+1 < len(lines) {
			settings = lines[i+1]
		}
	}
	var configured struct {
		Hooks map[string][]struct {
			Hooks []struct{ Type, Command string }
		}
	}
	if err := json.Unmarshal([]byte(settings), &configured); err != nil || len(configured.Hooks["Stop"]) != 1 || len(configured.Hooks["Stop"][0].Hooks) != 1 {
		t.Fatal("CLI Stop settings missing", settings, err)
	}
	hook := configured.Hooks["Stop"][0].Hooks[0]
	if hook.Type != "command" {
		t.Fatal("CLI Stop hook must run the synchronous engine command", hook)
	}
	output, err := exec.CommandContext(t.Context(), "sh", "-c", hook.Command).Output()
	var stopped struct{ Continue *bool }
	if err != nil || json.Unmarshal(output, &stopped) != nil || stopped.Continue == nil || *stopped.Continue {
		t.Fatal("CLI Stop hook did not prevent implicit model continuation", string(output), err)
	}
}
