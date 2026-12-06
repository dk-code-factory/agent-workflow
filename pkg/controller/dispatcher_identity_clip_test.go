//go:build linux

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDispatcherInstalledIdentityClipStopsLocalDescendants(t *testing.T) {
	requirePureTestIdentity(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	workspace := sessionWorkspace(t)
	host := `import json, os, subprocess, sys, time
def dispatch(context,engine):
    with open(os.path.join(context["scope"]["workspace"], "capture-phase.json")) as f:
        phase=json.load(f)
    engine.read_identity_capture_result(capture=phase["capture"],run_id=phase["run_id"])
    child="""import json, os, sys, time
pid,parent=os.getpid(),os.getppid()
def start(pid):
    with open('/proc/%d/stat'%pid) as f:
        return f.read().rsplit(')',1)[1].split()[19]
with open(sys.argv[1]+'.new','w') as f:
    json.dump({'child':pid,'parent':parent,'child_start':start(pid),'parent_start':start(parent)},f)
os.replace(sys.argv[1]+'.new',sys.argv[1])
time.sleep(60)
"""
    subprocess.Popen([sys.executable,'-I','-S','-B','-c',child,phase["pid_file"]])
    while not os.path.exists(phase["pid_file"]):
        time.sleep(.005)
    engine.read_identity_capture_result(capture=phase["capture"],run_id=phase["run_id"])
    time.sleep(60)
`
	capture, _ := identityCaptureIntents(t, workspace, host)
	server, client, _ := startSessionController(t, workspace, &identityCaptureBoundary{})
	first := callerContext(t, callerEnd(t, 5*time.Second))
	plan, _, _, err := server.captureDispatcherPlan(first, capture.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	capture.ExpectedIdentity = plan.Identity
	var projection workflows.DispatchProjection
	if err = client.CallDispatcher(first, "POST", "/dispatcher/start-identity-capture", capture, &projection, capture.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, projection.RunID, workflows.RunStatusSucceeded)
	pidFile := filepath.Join(workspace, "owned-local-child.json")
	phase, _ := json.Marshal(map[string]any{"capture": capture, "run_id": projection.RunID, "pid_file": pidFile})
	if err = os.WriteFile(filepath.Join(workspace, "capture-phase.json"), phase, 0600); err != nil {
		t.Fatal(err)
	}
	ops := DispatcherSessionOperations(server.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	read := ops.IdentityCaptureResult
	type processIdentity struct {
		pid, fd int
		start   string
	}
	handles := []processIdentity{}
	t.Cleanup(func() {
		for _, h := range handles {
			_ = unix.PidfdSendSignal(h.fd, unix.SIGKILL, nil, 0)
			_ = unix.Close(h.fd)
		}
	})
	stat := func(pid int) (string, error) {
		raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err != nil {
			return "", err
		}
		end := strings.LastIndexByte(string(raw), ')')
		fields := strings.Fields(string(raw[end+1:]))
		if end < 0 || len(fields) < 20 {
			return "", fmt.Errorf("invalid process identity")
		}
		return fields[19], nil
	}
	calls := 0
	var originalEnd int64
	ops.IdentityCaptureResult = func(ctx context.Context, r plugins.DispatchSessionRead) (*workflows.DispatchIdentityCaptureResult, error) {
		value, err := read(ctx, r)
		if err != nil {
			return nil, err
		}
		calls++
		originalEnd = value.CallerDeadline.EndNS
		if calls == 2 {
			var ids struct {
				Child, Parent int
				ChildStart    string `json:"child_start"`
				ParentStart   string `json:"parent_start"`
			}
			raw, err := os.ReadFile(pidFile)
			if err != nil || json.Unmarshal(raw, &ids) != nil {
				return nil, fmt.Errorf("child readiness unavailable")
			}
			for _, id := range []processIdentity{{pid: ids.Child, start: ids.ChildStart}, {pid: ids.Parent, start: ids.ParentStart}} {
				before, err := stat(id.pid)
				if err != nil || before != id.start {
					return nil, fmt.Errorf("wrong live child identity")
				}
				id.fd, err = unix.PidfdOpen(id.pid, 0)
				if err != nil {
					return nil, err
				}
				after, err := stat(id.pid)
				if err != nil || after != id.start {
					_ = unix.Close(id.fd)
					return nil, fmt.Errorf("child identity changed")
				}
				handles = append(handles, id)
			}
		}
		return value, nil
	}
	fresh := callerContext(t, callerEnd(t, 30*time.Second))
	var diagnostic bytes.Buffer
	result, err := plugins.Dispatch(fresh, python, capture.Intent.Scope.OriginalRoot, workspace, "original-iter", "dk-pr-iter", json.RawMessage(`{"request":"original Iter ingress"}`), &diagnostic, ops)
	if err == nil || len(result) != 0 || calls != 2 || len(handles) != 2 {
		t.Fatal("owned runtime did not clip authenticated result", string(result), calls, len(handles), err, diagnostic.String())
	}
	var tick unix.Timespec
	if clockErr := unix.ClockGettime(unix.CLOCK_MONOTONIC, &tick); clockErr != nil {
		t.Fatal(clockErr)
	}
	if originalEnd == 0 || tick.Nano() > originalEnd+int64(time.Second) {
		t.Fatal("local cleanup exceeded original end", tick.Nano(), originalEnd)
	}
	for _, h := range handles {
		start, err := stat(h.pid)
		if !os.IsNotExist(err) && (err != nil || start == h.start) {
			t.Fatal("original child/parent remains, including zombie", h.pid, err)
		}
	}
	runs, listErr := server.Store.List(t.Context())
	if listErr != nil || len(runs) != 1 {
		t.Fatal("clip created another workflow", len(runs), listErr)
	}
}

func TestDispatcherInstalledExpiredIdentityClipCannotContinuePython(t *testing.T) {
	requirePureTestIdentity(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	workspace := sessionWorkspace(t)
	host := `import json, os
def dispatch(context,engine):
    with open(os.path.join(context["scope"]["workspace"],"capture-phase.json")) as f:
        phase=json.load(f)
    engine.read_identity_capture_result(capture=phase["capture"],run_id=phase["run_id"])
    with open(os.path.join(context["scope"]["workspace"],"forbidden-local-continuation"),'w') as f:
        f.write('must never resume after expired capture')
    return {"continued":True}
`
	capture, _ := identityCaptureIntents(t, workspace, host)
	server, client, _ := startSessionController(t, workspace, &identityCaptureBoundary{})
	first := callerContext(t, callerEnd(t, 3*time.Second))
	plan, _, _, err := server.captureDispatcherPlan(first, capture.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	capture.ExpectedIdentity = plan.Identity
	var projection workflows.DispatchProjection
	if err = client.CallDispatcher(first, "POST", "/dispatcher/start-identity-capture", capture, &projection, capture.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, projection.RunID, workflows.RunStatusSucceeded)
	phase, _ := json.Marshal(map[string]any{"capture": capture, "run_id": projection.RunID})
	if err = os.WriteFile(filepath.Join(workspace, "capture-phase.json"), phase, 0600); err != nil {
		t.Fatal(err)
	}
	<-first.Done()
	// The actual completed receipt stays readable independently after expiry.
	var proof workflows.DispatchIdentityCaptureResult
	if err = client.Call(t.Context(), "POST", "/dispatcher/read-identity-capture-result", plugins.DispatchIdentityCaptureRead{Capture: capture, RunID: projection.RunID}, &proof); err != nil || !proof.Ready {
		t.Fatal(proof, err)
	}
	fresh := callerContext(t, callerEnd(t, 30*time.Second))
	ops := DispatcherSessionOperations(server.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	var diagnostic bytes.Buffer
	result, err := plugins.Dispatch(fresh, python, capture.Intent.Scope.OriginalRoot, workspace, "original-iter", "dk-pr-iter", json.RawMessage(`{"request":"original Iter ingress"}`), &diagnostic, ops)
	if err == nil || len(result) != 0 {
		t.Fatal("expired receipt resumed Python", string(result), err)
	}
	if _, statErr := os.Stat(filepath.Join(workspace, "forbidden-local-continuation")); !os.IsNotExist(statErr) {
		t.Fatal("Python local work ran after expired result", statErr)
	}
	runs, listErr := server.Store.List(t.Context())
	if listErr != nil || len(runs) != 1 {
		t.Fatal("expired continuation admitted new root", len(runs), listErr)
	}
}

type identityClipBlockingRunner struct {
	*clirunner.Runner
	block   atomic.Bool
	entered chan struct{}
	stopped chan struct{}
}

func (r *identityClipBlockingRunner) InspectPlanRuntime(ctx context.Context, request clirunner.PlanAdmissionRequest) clirunner.PlanAdmissionReport {
	if !r.block.Load() {
		return r.Runner.InspectPlanRuntime(ctx, request)
	}
	close(r.entered)
	<-ctx.Done()
	close(r.stopped)
	return clirunner.PlanAdmissionReport{}
}

func TestDispatcherInstalledIdentityClipCancelsSemanticHTTP(t *testing.T) {
	requirePureTestIdentity(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	workspace := sessionWorkspace(t)
	host := `import json, os
def dispatch(context,engine):
    with open(os.path.join(context["scope"]["workspace"],"capture-phase.json")) as f:
        phase=json.load(f)
    engine.read_identity_capture_result(capture=phase["capture"],run_id=phase["run_id"])
    return engine.inspect_identity_capture(capture=phase["capture"])
`
	capture, _ := identityCaptureIntents(t, workspace, host)
	server, client, _ := startSessionController(t, workspace, &identityCaptureBoundary{})
	first := callerContext(t, callerEnd(t, 5*time.Second))
	plan, _, _, err := server.captureDispatcherPlan(first, capture.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	capture.ExpectedIdentity = plan.Identity
	var projection workflows.DispatchProjection
	if err = client.CallDispatcher(first, "POST", "/dispatcher/start-identity-capture", capture, &projection, capture.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, projection.RunID, workflows.RunStatusSucceeded)
	phase, _ := json.Marshal(map[string]any{"capture": capture, "run_id": projection.RunID})
	if err = os.WriteFile(filepath.Join(workspace, "capture-phase.json"), phase, 0600); err != nil {
		t.Fatal(err)
	}
	original, ok := server.Executor.Agents.(*clirunner.Runner)
	if !ok {
		t.Fatal("fixture lacks actual configured runner")
	}
	blocking := &identityClipBlockingRunner{Runner: original, entered: make(chan struct{}), stopped: make(chan struct{})}
	server.Executor.Agents = blocking
	ops := DispatcherSessionOperations(server.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	inspect := ops.InspectPlan
	ops.InspectPlan = func(ctx context.Context, i plugins.DispatchSessionIntent) (*plugins.DispatchPlanEvidence, error) {
		blocking.block.Store(true)
		return inspect(ctx, i)
	}
	fresh := callerContext(t, callerEnd(t, 30*time.Second))
	var diagnostic bytes.Buffer
	result, err := plugins.Dispatch(fresh, python, capture.Intent.Scope.OriginalRoot, workspace, "original-iter", "dk-pr-iter", json.RawMessage(`{"request":"original Iter ingress"}`), &diagnostic, ops)
	if err == nil || len(result) != 0 {
		t.Fatal("semantic HTTP outlived original capture end", string(result), err)
	}
	select {
	case <-blocking.entered:
	default:
		t.Fatal("actual configured HTTP inspection did not start", diagnostic.String(), err)
	}
	select {
	case <-blocking.stopped:
	case <-time.After(time.Second):
		t.Fatal("in-flight actual HTTP request was not canceled")
	}
	runs, listErr := server.Store.List(t.Context())
	if listErr != nil || len(runs) != 1 {
		t.Fatal("semantic wait admitted another workflow", len(runs), listErr)
	}
}
