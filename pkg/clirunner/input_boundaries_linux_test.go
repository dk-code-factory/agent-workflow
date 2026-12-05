//go:build linux

package clirunner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/unix"
)

func TestMCPShutdownJoinsAServerThatIgnoresInputEOF(t *testing.T) {
	if path := os.Getenv("AW_STUBBORN_MCP_FIXTURE"); path != "" {
		if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			os.Exit(2)
		}
		// A failing assertion in the parent cannot leave this fixture indefinitely.
		time.AfterFunc(6*time.Second, func() { os.Exit(3) })
		server := mcp.NewServer(&mcp.Implementation{Name: "ignores-eof", Version: "1"}, nil)
		_ = server.Run(context.Background(), &mcp.StdioTransport{})
		select {}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(t.TempDir(), "server.pid")
	t.Setenv("AW_STUBBORN_MCP_PATH", pidPath)
	r := Runner{Workspace: t.TempDir(), Config: Config{MCPServers: map[string]MCPServer{"fixture": {
		Transport: "stdio", Command: self, Args: []string{"-test.run=^TestMCPShutdownJoinsAServerThatIgnoresInputEOF$"},
		Environment: map[string]string{"AW_STUBBORN_MCP_FIXTURE": "AW_STUBBORN_MCP_PATH"},
	}}}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, closeSession, err := r.mcpSession(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession()
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	closeSession()
	if err := unix.Kill(pid, 0); err != unix.ESRCH {
		t.Fatal("supervised MCP server survived session shutdown", err)
	}
}

func TestCodexPreparationFailureClosesEveryPipeEnd(t *testing.T) {
	previous := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(previous)
	count := func() int {
		files, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	// Initialize the process's poller before taking the descriptor baseline.
	cmd := exec.Command("/never-started")
	_, _, closePipes, err := codexSessionPipes(cmd)
	if err != nil {
		t.Fatal(err)
	}
	closePipes()
	before := count()
	root := t.TempDir()
	r := Runner{Workspace: root}
	for range 10 {
		agent := Agent{Command: "/never-started", Authentication: Authentication{Mode: "api-key"}, Execution: Execution{Mode: "container"}}
		_, err := r.codexTurn(t.Context(), agent, workflows.SessionRequest{}, nil)
		if err == nil || !strings.Contains(err.Error(), "originating workspace owner") {
			t.Fatal("wrong preparation failure", err)
		}
	}
	if after := count(); after != before {
		t.Fatalf("preparation leaked descriptors: before=%d after=%d", before, after)
	}
	for range 10 {
		cmd := exec.Command("/never-started")
		cmd.Stdin = bytes.NewReader(nil)
		if _, _, _, err := codexSessionPipes(cmd); err == nil {
			t.Fatal("preconfigured stdin accepted")
		}
	}
	if after := count(); after != before {
		t.Fatalf("partial pipe allocation leaked descriptors: before=%d after=%d", before, after)
	}
}

func TestSpecialCredentialAndConfigFilesRejectWithoutBlocking(t *testing.T) {
	if path := os.Getenv("AW_BOUNDED_INPUT_FIXTURE"); path != "" {
		if _, err := nativeCodexCredentials(Agent{Authentication: Authentication{CredentialFile: path}}); err == nil {
			t.Fatal("FIFO credential accepted")
		}
		if _, err := LoadConfig(path); err == nil {
			t.Fatal("FIFO config accepted")
		}
		config := filepath.Join(t.TempDir(), "agents.yml")
		if err := os.WriteFile(config, []byte("agents:\n  task:\n    provider: codex-app-server\n    authentication: {mode: api-key}\n    instructions: [/dev/zero]\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(config); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatal("unbounded instruction source accepted", err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "credentials-fifo")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestSpecialCredentialAndConfigFilesRejectWithoutBlocking$")
	cmd.Env = append(os.Environ(), "AW_BOUNDED_INPUT_FIXTURE="+path)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatal(fmt.Sprintf("special-file rejection failed: %v: %s", err, output))
	}
}
