//go:build darwin || linux

package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDispatcherWorkflowResultStalledHostDeadlineJoinsCleanup(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root, descriptor := dispatcherFixture(t)
	put(t, root, "host/main.py", `import os,time
def dispatch(context,engine):
    engine.read_workflow_result(workflow={"exact":"binding"},run_id="original")
    print("RESULT_HOST_STALLED="+str(os.getpid()),flush=True)
    while True:
        time.sleep(60)
`)
	writeDispatcherDescriptor(t, root, descriptor)
	captured, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := captured.DispatcherManifest("demo")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var diagnostic bytes.Buffer
	calls := 0
	start := time.Now()
	raw, err := captured.runDispatcher(ctx, python, "demo", *manifest, json.RawMessage(`{}`), &diagnostic, func(_ context.Context, call dispatcherCall) (json.RawMessage, error) {
		calls++
		if call.Operation != "read_workflow_result" {
			t.Fatal("unexpected operation before host stall", call.Operation)
		}
		return json.RawMessage(`{"ready":true,"outputs":{"complete":false}}`), nil
	})
	if err == nil || len(raw) != 0 || ctx.Err() != context.DeadlineExceeded || calls != 1 || time.Since(start) > 5*time.Second {
		t.Fatalf("stalled host escaped its local deadline: calls=%d elapsed=%s err=%v context=%v", calls, time.Since(start), err, ctx.Err())
	}
	const marker = "RESULT_HOST_STALLED="
	text := diagnostic.String()
	position := strings.Index(text, marker)
	if position < 0 {
		t.Fatal("host did not reach its post-read stall", text)
	}
	pidText := strings.Fields(text[position+len(marker):])[0]
	pid, parseErr := strconv.Atoi(pidText)
	if parseErr != nil || pid <= 0 {
		t.Fatal("missing owned stalled process identity", pidText, parseErr)
	}
	// The method returned only after the supervisor joined cleanup: the actual
	// stalled interpreter is gone, not merely abandoned behind a test timeout.
	if aliveErr := syscall.Kill(pid, 0); aliveErr != syscall.ESRCH {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("owned stalled interpreter survived joined cleanup", pid, aliveErr)
	}
}
