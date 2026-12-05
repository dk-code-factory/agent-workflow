package workflows

import (
	"context"
	"os"
	"os/exec"
	"runtime/debug"
	"testing"
	"time"
)

// Keep the destructive regression in a disposable process with a small stack.
// An unguarded validator must not take down the test runner or controller.
func TestToolSchemaCycleDoesNotCrash(t *testing.T) {
	if os.Getenv("AW_SCHEMA_CYCLE_FIXTURE") == "1" {
		debug.SetMaxStack(4 << 20)
		if err := validateToolArguments(ToolDefinition{InputSchema: []byte(`{"type":"object","$ref":"#"}`)}, map[string]any{}); err == nil {
			t.Fatal("cyclic schema accepted")
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestToolSchemaCycleDoesNotCrash$", "-test.count=1")
	cmd.Env = append(os.Environ(), "AW_SCHEMA_CYCLE_FIXTURE=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tool validation process failed: %v\n%.2000s", err, out)
	}
	if err := validateToolArguments(ToolDefinition{InputSchema: []byte(`{"type":"object","properties":{"next":{"$ref":"#"}}}`)}, map[string]any{"next": map[string]any{}}); err != nil {
		t.Fatal("legitimate recursive tool input rejected", err)
	}
}
