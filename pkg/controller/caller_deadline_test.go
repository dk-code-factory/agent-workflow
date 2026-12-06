//go:build linux

package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

func callerEnd(t *testing.T, duration time.Duration) int64 {
	t.Helper()
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		t.Fatal(err)
	}
	return ts.Nano() + int64(duration)
}
func callerContext(t *testing.T, end int64) context.Context {
	t.Helper()
	ctx, cancel, err := plugins.WithDispatcherCallerEnd(t.Context(), strconv.FormatInt(end, 10))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	return ctx
}

type callerDeadlineBoundary struct {
	installedHelperBoundary
	controls []*workflows.HelperCallerDeadline
}

func (b *callerDeadlineBoundary) RunContainerAction(ctx context.Context, req workflows.ContainerActionRequest) (workflows.ContainerActionResponse, error) {
	b.mu.Lock()
	b.controls = append(b.controls, req.CallerDeadline)
	b.mu.Unlock()
	return b.installedHelperBoundary.RunContainerAction(ctx, req)
}
func deadlineController(t *testing.T, workspace string, boundary *callerDeadlineBoundary, maxRuns int) (*Server, *Client, func()) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.WalkDir(filepath.Join(workspace, ".agent-workflow/assets"), func(name string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(name, 0700)
			}
			return err
		})
	})
	store, err := workflows.OpenSQLite(filepath.Join(workspace, ".agent-workflow"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Dir: store.Dir, Store: store, MaxRuns: maxRuns, Executor: &workflows.Executor{Store: store, WorkspaceDir: workspace, MaxParallel: 2, Boundary: boundary}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("controller did not stop")
			}
			store.Close()
		})
	}
	t.Cleanup(stop)
	client := NewClient(store.Dir)
	until := time.Now().Add(5 * time.Second)
	for client.Call(ctx, "GET", "/health", nil, nil) != nil {
		if time.Now().After(until) {
			t.Fatal("controller did not start")
		}
		time.Sleep(time.Millisecond)
	}
	return s, client, stop
}
func deadlineIntent(t *testing.T, workspace string) plugins.DispatchIntent {
	t.Helper()
	intent := dispatcherHTTPIntent(t, workspace)
	main := `on: {workflow_call: {inputs: {payload: {type: string}}}}
jobs:
  child:
    uses: workflows/helper.yml
`
	helper := `on: {workflow_call: {}}
jobs:
  action:
    container: ubuntu:24.04
    steps:
    - id: result
      argv: [helper]
      protocol: action-v1
      caller-deadline: original-context-v1
      effect: read_only
      input-schema: {type: object}
      output-schema: {type: object}
      input: {exact: 9007199254740993}
`
	for name, raw := range map[string]string{"main.yml": main, "helper.yml": helper} {
		if err := os.WriteFile(filepath.Join(intent.DerivedRoot, "workflows", name), []byte(raw), 0644); err != nil {
			t.Fatal(err)
		}
	}
	captured, err := plugins.Capture(intent.DerivedRoot)
	if err != nil {
		t.Fatal(err)
	}
	intent.DerivedDigest = captured.Digest()
	return intent
}

func TestControllerOriginalCallerDeadlineIngressHelperAndRestart(t *testing.T) {
	workspace := t.TempDir()
	intent := deadlineIntent(t, workspace)
	boundary := &callerDeadlineBoundary{}
	s, client, stop := deadlineController(t, workspace, boundary, 1)
	end := callerEnd(t, 20*time.Second)
	ctx := callerContext(t, end)
	var run workflows.Run
	if err := client.CallDispatcher(ctx, "POST", "/runs", StartRequest{Dispatcher: &intent}, &run, intent.Scope); err != nil {
		t.Fatal(err)
	}
	run = awaitStatus(t, client, run.ID, workflows.RunStatusSucceeded)
	_, snap, err := s.Store.Load(t.Context(), run.ID)
	if err != nil || snap.CallerDeadline == nil || snap.CallerDeadline.EndNS > end {
		t.Fatal("original budget was not admitted", snap.CallerDeadline, err)
	}
	saved := *snap.CallerDeadline
	// The original caller end binds every actual helper lifecycle hook, including
	// reusable children. The scheduler's historical 30-minute cap cannot replace it.
	boundary.mu.Lock()
	controls := append([]*workflows.HelperCallerDeadline(nil), boundary.controls...)
	boundary.mu.Unlock()
	if len(controls) < 2 {
		t.Fatal("no helper lifecycle observed", len(controls))
	}
	for _, control := range controls {
		if control == nil || control.EndNS > end || control.Scope.Context.RunID == "" || control.Scope.RuntimeOwner.RunID == "" {
			t.Fatal("helper extended or lost original owner", control)
		}
	}
	child := run.Jobs["child"].ChildRunID
	_, childSnap, err := s.Store.Load(t.Context(), child)
	if err != nil || !reflect.DeepEqual(childSnap.CallerDeadline, &saved) {
		t.Fatal("child lost original budget", childSnap.CallerDeadline, err)
	}
	// A later invocation and a shorter invocation reconcile the original result,
	// and must never overwrite the retained end after a lost response.
	for _, d := range []time.Duration{time.Minute, time.Second} {
		var same workflows.Run
		if err := client.CallDispatcher(callerContext(t, callerEnd(t, d)), "POST", "/runs", StartRequest{Dispatcher: &intent}, &same, intent.Scope); err != nil || same.ID != run.ID {
			t.Fatal("duplicate changed attempt", same, err)
		}
		_, current, err := s.Store.Load(t.Context(), run.ID)
		if err != nil || !reflect.DeepEqual(current.CallerDeadline, &saved) {
			t.Fatal("duplicate renewed deadline", current.CallerDeadline, err)
		}
	}
	stop()
	s, client, stop = deadlineController(t, workspace, boundary, 1)
	defer stop()
	var same workflows.Run
	if err := client.CallDispatcher(callerContext(t, callerEnd(t, time.Minute)), "POST", "/runs", StartRequest{Dispatcher: &intent}, &same, intent.Scope); err != nil || same.ID != run.ID {
		t.Fatal("restart changed original", same, err)
	}
	_, current, err := s.Store.Load(t.Context(), run.ID)
	if err != nil || !reflect.DeepEqual(current.CallerDeadline, &saved) || boundary.executions() != 1 {
		t.Fatal("restart renewed/replayed", current.CallerDeadline, err, boundary.executions())
	}
}

func TestControllerOriginalCallerDeadlineTransportRejectsForgedScope(t *testing.T) {
	scope := dispatcherHTTPIntent(t, t.TempDir()).Scope
	ctx := callerContext(t, callerEnd(t, time.Minute))
	d, err := plugins.CaptureDispatcherCallerDeadline(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"scope", "boot", "unknown", "nil", "duplicate-header", "extra-json"} {
		t.Run(change, func(t *testing.T) {
			control := callerDeadlineTransport{Scope: scope, Deadline: d}
			copy := *d
			control.Deadline = &copy
			switch change {
			case "scope":
				control.Scope.RequestID = "foreign"
			case "boot":
				control.Deadline.BootID = strings.Repeat("0", 36)
			case "nil":
				control.Deadline = nil
			}
			raw, _ := json.Marshal(control)
			if change == "unknown" {
				raw = append(raw[:len(raw)-1], []byte(`,"allowance":600}`)...)
			}
			if change == "extra-json" {
				raw = append(raw, []byte(` {}`)...)
			}
			r := httptest.NewRequest("POST", "/dispatcher/start-workflow", nil)
			r.Header.Set(callerDeadlineHeader, string(raw))
			if change == "duplicate-header" {
				r.Header.Add(callerDeadlineHeader, string(raw))
			}
			if _, cancel, err := originalCallerContext(r, scope); err == nil {
				cancel()
				t.Fatal("accepted foreign control")
			}
		})
	}
	raw, _ := json.Marshal(plugins.DispatchWorkflowIntent{Intent: plugins.DispatchIntent{Scope: scope}})
	raw = append(raw[:len(raw)-1], []byte(`,"caller_deadline":{"end_ns":9223372036854775807}}`)...)
	var forged plugins.DispatchWorkflowIntent
	if err := json.Unmarshal(raw, &forged); err == nil {
		t.Fatal("host JSON forged original caller control")
	}
	// A normal context or host-supplied JSON value cannot activate the marker.
	if d, err := plugins.CaptureDispatcherCallerDeadline(context.Background(), scope); err != nil || d != nil {
		t.Fatal("created default budget", d, err)
	}
}

func TestControllerOriginalCallerDeadlineQueuedRestartCannotRenew(t *testing.T) {
	for _, change := range []string{"expired", "foreign-boot"} {
		t.Run(change, func(t *testing.T) {
			workspace := t.TempDir()
			intent := deadlineIntent(t, workspace)
			boundary := &callerDeadlineBoundary{}
			s, client, stop := deadlineController(t, workspace, boundary, 1)
			// Occupy scheduler capacity without launching a production operation. The
			// admitted original must survive a cold restart while still queued.
			s.mu.Lock()
			s.active["fixture-capacity"] = func() {}
			s.mu.Unlock()
			end := callerEnd(t, 500*time.Millisecond)
			var run workflows.Run
			if err := client.CallDispatcher(callerContext(t, end), "POST", "/runs", StartRequest{Dispatcher: &intent}, &run, intent.Scope); err != nil {
				t.Fatal(err)
			}
			_, snap, err := s.Store.Load(t.Context(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			original := *snap.CallerDeadline
			if change == "foreign-boot" {
				// Simulate opening the same retained state on another Linux boot. No raw
				// monotonic number from a previous boot can confer execution allowance.
				stop()
				db, err := sql.Open("sqlite", filepath.Join(workspace, ".agent-workflow/state.db"))
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec("UPDATE runs SET snapshot=json_set(snapshot,'$.caller_deadline.boot_id',?) WHERE id=?", "00000000-0000-0000-0000-000000000000", run.ID)
				db.Close()
				if err != nil {
					t.Fatal(err)
				}
			} else {
				stop()
				time.Sleep(510 * time.Millisecond)
			}
			s, client, stop = deadlineController(t, workspace, boundary, 1)
			defer stop()
			result := awaitStatus(t, client, run.ID, workflows.RunStatusNeedsAttention)
			_, after, err := s.Store.Load(t.Context(), run.ID)
			if err != nil || after.CallerDeadline == nil || after.CallerDeadline.EndNS != original.EndNS || boundary.executions() != 0 || result.Error == "" {
				t.Fatal("restart renewed or erased original budget", after.CallerDeadline, result, err)
			}
			if _, err := s.Executor.Resume(t.Context(), run.ID, nil, false); err == nil {
				t.Fatal("direct resume bypassed original deadline")
			}
			boundary.mu.Lock()
			defer boundary.mu.Unlock()
			if len(boundary.controls) != 0 {
				t.Fatal("recovery launched helper hooks", boundary.controls)
			}
		})
	}
}

func TestControllerOriginalCallerDeadlineCancellationAndStaleOwner(t *testing.T) {
	workspace := t.TempDir()
	intent := deadlineIntent(t, workspace)
	boundary := &callerDeadlineBoundary{}
	s, client, _ := deadlineController(t, workspace, boundary, 1)
	s.mu.Lock()
	s.active["fixture-capacity"] = func() {}
	s.mu.Unlock()
	var run workflows.Run
	ctx, cancel := context.WithCancel(callerContext(t, callerEnd(t, 20*time.Second)))
	cancel()
	if err := client.CallDispatcher(ctx, "POST", "/runs", StartRequest{Dispatcher: &intent}, &run, intent.Scope); err == nil {
		t.Fatal("canceled caller admitted")
	}
	if err := client.CallDispatcher(callerContext(t, callerEnd(t, 20*time.Second)), "POST", "/runs", StartRequest{Dispatcher: &intent}, &run, intent.Scope); err != nil {
		t.Fatal(err)
	}
	if err := client.Call(t.Context(), "POST", "/runs/"+run.ID+"/cancel", nil, nil); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	delete(s.active, "fixture-capacity")
	s.mu.Unlock()
	s.wake <- struct{}{}
	awaitStatus(t, client, run.ID, workflows.RunStatusCanceled)
	if boundary.executions() != 0 {
		t.Fatal("canceled queued root executed")
	}
	// A stale controller owner cannot claim the same original generation after
	// cancellation, even while its physical caller end is still in the future.
	s.mu.Lock()
	s.active["fixture-capacity"] = func() {}
	s.mu.Unlock()
	_, before, err := s.Store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := s.Store.QueueResume(t.Context(), run.ID, "explicit-new-owner", false, 128)
	if err != nil || queued.Generation <= run.Generation {
		t.Fatal("resume did not fence owner", queued, err)
	}
	if err := s.Store.Save(t.Context(), &run); err == nil {
		t.Fatal("stale owner wrote after resume")
	}
	_, after, err := s.Store.Load(t.Context(), run.ID)
	if err != nil || !reflect.DeepEqual(before.CallerDeadline, after.CallerDeadline) || boundary.executions() != 0 {
		t.Fatal("owner transition renewed original budget", after.CallerDeadline, err)
	}
}

// This is the public generated-host path through pure/configured inspection,
// the typed asynchronous controller transport and the real helper lifecycle.
// Only the provider/container implementation is the existing explicit fixture.
func TestDispatcherInstalledOriginalCallerDeadline(t *testing.T) {
	requirePureTestIdentity(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	writePackage(t, source, "dispatch-original-deadline", "data", `on:
  workflow_call:
    secrets: {github_token: {required: true}}
jobs:
  completion:
    uses: workflows/helper.yml
    with: {operation: completion, payload: {exact: 9007199254740993}}
    secrets: {github_token: '${{ secrets.github_token }}'}
`)
	descriptor, err := plugins.ReadDescriptor(source)
	if err != nil {
		t.Fatal(err)
	}
	descriptor.Skills[0].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py"}
	raw, err := yaml.Marshal(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	helper := string(mustReadDispatcherFile(t, filepath.Join("..", "clirunner", "testdata", "captured-consumer", "helper.yml")))
	helper = strings.Replace(helper, "protocol: action-v1", "protocol: action-v1\n      caller-deadline: original-context-v1", 1)
	for name, data := range map[string][]byte{
		"plugin.yaml": raw, "host/main.py": []byte(installedWorkflowDispatcher), "workflows/helper.yml": []byte(helper),
		"workflows/helpers/action.py": []byte("raise RuntimeError('unconfigured helper execution forbidden')\n"),
		"workflows/agents/leaf.yaml":  []byte("name: leaf\ndescription: Helper asset\ninstructions: Never executed\n"),
	} {
		name = filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	output := filepath.Join(t.TempDir(), "dist")
	if _, err := plugins.Build(source, output, []string{"codex", "claude"}); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(output, "dispatch-original-deadline", "plugins", "dispatch-original-deadline")
	workspace := sessionWorkspace(t)
	boundary := &callerDeadlineBoundary{}
	t.Setenv("DISPATCH_HELPER_FIXTURE_REFERENCE", "fixture-private-helper-token")
	s, client, stop := startSessionController(t, workspace, boundary)
	ops := DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	end := callerEnd(t, 30*time.Second)
	ctx := callerContext(t, end)
	phase := map[string]any{"operation": "pure"}
	invoke := func(operation, identity, pure string) (json.RawMessage, error) {
		phase["operation"], phase["identity"], phase["pure_identity"] = operation, identity, pure
		raw, _ := json.Marshal(phase)
		if err := os.WriteFile(filepath.Join(workspace, "phase.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return plugins.Dispatch(ctx, python, installed, workspace, "original-deadline-workflow", "task", json.RawMessage(`{"request":"original-deadline"}`), os.Stderr, ops)
	}
	raw, err = invoke("pure", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var pure plugins.DispatchPlanEvidence
	if json.Unmarshal(raw, &pure) != nil || !pure.Bound {
		t.Fatal("pure plan not bound", string(raw))
	}
	raw, err = invoke("inspect", "", pure.Identity)
	if err != nil {
		t.Fatal(err)
	}
	var plan plugins.DispatchPlanEvidence
	if json.Unmarshal(raw, &plan) != nil || !plan.Bound {
		t.Fatal("actual controller not bound", string(raw))
	}
	raw, err = invoke("start", plan.Identity, pure.Identity)
	if err != nil {
		t.Fatal(err)
	}
	var projection workflows.DispatchProjection
	if json.Unmarshal(raw, &projection) != nil || projection.RunID == "" {
		t.Fatal("missing original run", string(raw))
	}
	awaitDispatcherSessionStatus(t, client, projection.RunID, workflows.RunStatusSucceeded)
	_, snap, err := s.Store.Load(t.Context(), projection.RunID)
	if err != nil || snap.CallerDeadline == nil || snap.CallerDeadline.EndNS > end {
		t.Fatal("typed ingress lost original end", snap.CallerDeadline, err)
	}
	original := *snap.CallerDeadline
	boundary.mu.Lock()
	controls := append([]*workflows.HelperCallerDeadline(nil), boundary.controls...)
	boundary.mu.Unlock()
	if len(controls) < 2 {
		t.Fatal("no actual helper hooks", len(controls))
	}
	for _, control := range controls {
		if control == nil || control.EndNS > end {
			t.Fatal("typed transport extended original end", control)
		}
	}
	stop()
	s, client, stop = startSessionController(t, workspace, boundary)
	defer stop()
	ops = DispatcherSessionOperations(s.Dir, workspace, func(ctx context.Context) error { return client.Call(ctx, "GET", "/health", nil, nil) })
	ctx = callerContext(t, callerEnd(t, time.Minute))
	raw, err = invoke("start", plan.Identity, pure.Identity)
	if err != nil {
		t.Fatal(err)
	}
	var retained workflows.DispatchProjection
	if json.Unmarshal(raw, &retained) != nil || retained.RunID != projection.RunID || boundary.executions() != 1 {
		t.Fatal("typed restart replayed/replaced original", string(raw), boundary.executions())
	}
	_, snap, err = s.Store.Load(t.Context(), projection.RunID)
	if err != nil || !reflect.DeepEqual(snap.CallerDeadline, &original) {
		t.Fatal("typed recovery renewed end", snap.CallerDeadline, err)
	}
}
