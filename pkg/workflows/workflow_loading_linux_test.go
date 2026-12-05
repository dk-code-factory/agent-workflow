package workflows

import (
	"context"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkflowDiscoveryAndLoadRejectFIFOs(t *testing.T) {
	const helper = "WORKFLOW_DISCOVERY_FIFO_TEST"
	if os.Getenv(helper) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkflowDiscoveryAndLoadRejectFIFOs$")
		command.Env = append(os.Environ(), helper+"=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("FIFO helper: %v: %s", err, output)
		}
		return
	}
	root := t.TempDir()
	writeWorkflow(t, root, "valid.yml", "jobs: {x: {steps: [{argv: [echo]}]}}")
	if err := unix.Mkfifo(filepath.Join(root, "workflows", "block.yml"), 0600); err != nil {
		t.Fatal(err)
	}
	executor := &Executor{WorkspaceDir: root}
	definitions, err := executor.Discover()
	if err != nil || len(definitions) != 1 || definitions[0].Ref != "workflows/valid.yml" {
		t.Fatalf("discovery: %+v, %v", definitions, err)
	}
	if _, err := executor.Load("workflows/block.yml"); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("direct FIFO load: %v", err)
	}
	// A referenced special file also fails instead of blocking closure loading.
	writeWorkflow(t, root, "parent.yml", "jobs: {x: {uses: workflows/block.yml}}")
	if _, err := executor.Load("workflows/parent.yml"); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("reusable FIFO load: %v", err)
	}
}
