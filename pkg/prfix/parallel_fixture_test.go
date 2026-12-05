package prfix

import (
	"flag"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

// Recovery fixtures change process-wide provider/configuration variables. Run
// each complete test in its own copy of the race-instrumented test executable
// so independent fixtures can overlap without sharing that environment.
func isolatedRecoveryFixture(t *testing.T) bool {
	t.Helper()
	const variable = "AW_PRFIX_ISOLATED_RECOVERY"
	if os.Getenv(variable) == t.Name() || recoveryFixtureNeedsInProcess() {
		return false
	}
	t.Parallel()
	args := []string{"-test.run=^" + regexp.QuoteMeta(t.Name()) + "$", "-test.count=1", "-test.parallel=1"}
	if deadline, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+time.Until(deadline).String())
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
	cleanup, err := process.Supervise(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	cmd.WaitDelay = 5 * time.Second
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, variable+"=") && !strings.HasPrefix(value, "GORACE=") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, variable+"="+t.Name(), "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated recovery fixture: %v\n%s", err, output)
	}
	t.Logf("%s", output)
	return true
}

// Keep focused subtest selection, coverage and profiling on the original test
// process. Their filters and output files belong to the invoking Go command.
func recoveryFixtureNeedsInProcess() bool {
	if strings.Contains(flag.Lookup("test.run").Value.String(), "/") || testing.Short() {
		return true
	}
	for _, name := range []string{"test.cpuprofile", "test.memprofile", "test.blockprofile", "test.mutexprofile", "test.trace", "test.coverprofile", "test.gocoverdir"} {
		if value := flag.Lookup(name); value != nil && value.Value.String() != "" {
			return true
		}
	}
	return false
}

func TestRecoveryFixturePreservesFocusedSelectionAndProfiles(t *testing.T) {
	for _, item := range []struct{ name, value string }{
		{"test.run", "TestRecovery/case"},
		{"test.cpuprofile", "fixture.cpu"},
		{"test.memprofile", "fixture.memory"},
		{"test.short", "true"},
	} {
		t.Run(item.name, func(t *testing.T) {
			original := flag.Lookup(item.name).Value.String()
			if err := flag.Set(item.name, item.value); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := flag.Set(item.name, original); err != nil {
					t.Error(err)
				}
			})
			if !recoveryFixtureNeedsInProcess() {
				t.Fatal("test selection or profile would be lost in a child")
			}
		})
	}
}
