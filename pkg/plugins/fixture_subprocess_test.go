package plugins

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"testing"
	"time"
)

// fixtureSubprocess contains stuck fixture goroutines in a disposable process.
// Only the parent owns the temporary tree; Run waits before parent cleanup.
func fixtureSubprocess(t *testing.T, budget time.Duration) bool {
	t.Helper()
	const marker = "WORKFLOW_FIXTURE_SUBPROCESS"
	if os.Getenv(marker) == t.Name() {
		return false
	}
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1")
	command.WaitDelay = time.Second
	command.Env = append(os.Environ(), marker+"="+t.Name(), "TMPDIR="+t.TempDir())
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("fixture subprocess did not finish: %v (%v)\n%s", err, ctx.Err(), output)
	}
	return true
}
