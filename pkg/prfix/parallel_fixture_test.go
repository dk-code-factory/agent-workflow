package prfix

import (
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
	if os.Getenv(variable) == t.Name() {
		return false
	}
	t.Parallel()
	args := []string{"-test.run=^" + regexp.QuoteMeta(t.Name()) + "$", "-test.count=1", "-test.parallel=1"}
	if deadline, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+time.Until(deadline).String())
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
	process.Configure(cmd)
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
