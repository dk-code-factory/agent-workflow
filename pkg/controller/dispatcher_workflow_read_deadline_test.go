//go:build linux

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/testutil"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func workflowReadUnixClient(t *testing.T, handler http.Handler) *Client {
	t.Helper()
	socket := filepath.Join(testutil.SocketDir(t), "read.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
		transport.CloseIdleConnections()
	})
	return &Client{HTTP: &http.Client{Transport: transport}}
}

func TestDispatcherWorkflowReadUnixExistingDeadlineAndNoEnd(t *testing.T) {
	scope := dispatcherHTTPIntent(t, t.TempDir()).Scope
	type observation struct {
		present  bool
		end      int64
		deadline bool
		scope    plugins.DispatchScope
	}
	seen := make(chan observation, 4)
	client := workflowReadUnixClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var control callerDeadlineTransport
		raw := r.Header.Get(callerDeadlineHeader)
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &control); err != nil {
				t.Error(err)
			}
		}
		ctx, cancel, err := originalCallerContext(r, scope)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		defer cancel()
		_, bounded := ctx.Deadline()
		end := int64(0)
		if control.Deadline != nil {
			end = control.Deadline.EndNS
		}
		seen <- observation{present: raw != "", end: end, deadline: bounded, scope: control.Scope}
		_, _ = w.Write([]byte(`{}`))
	}))
	for _, endpoint := range []string{"/dispatcher/lookup-workflow", "/dispatcher/workflow-status", "/dispatcher/read-workflow-result", "/dispatcher/read-workflow-gates"} {
		originalEnd := callerEnd(t, 5*time.Second)
		ctx := callerContext(t, originalEnd)
		if err := client.callDispatcherWorkflowRead(ctx, endpoint, map[string]any{}, nil, scope); err != nil {
			t.Fatal(err)
		}
		got := <-seen
		if !got.present || !got.deadline || got.scope != scope || got.end > originalEnd {
			t.Fatal("original bound not preserved", got, originalEnd)
		}
	}
	// A bounded ordinary caller without the opt-in marker still carries ONLY
	// its current context's end, exactly like the existing status-wait bridge.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ceiling := callerEnd(t, time.Second)
	if err := client.callDispatcherWorkflowRead(ctx, "/dispatcher/lookup-workflow", nil, nil, scope); err != nil {
		t.Fatal(err)
	}
	got := <-seen
	if !got.present || !got.deadline || got.end > ceiling {
		t.Fatal(got, ceiling)
	}
	// No deadline must not create a default end or retry allowance.
	if err := client.callDispatcherWorkflowRead(context.Background(), "/dispatcher/lookup-workflow", nil, nil, scope); err != nil {
		t.Fatal(err)
	}
	got = <-seen
	if got.present || got.deadline {
		t.Fatal("unbounded caller gained an end", got)
	}
	if err := client.callDispatcherWorkflowRead(t.Context(), "/dispatcher/start-workflow", nil, nil, scope); err == nil {
		t.Fatal("read transport accepted execution operation")
	}
}

// Ordinary dispatcher callers have no explicit context deadline, but the HTTP
// client already limits the request. The server needs that same end to discard
// an advancing family and repeat the complete proof while the call is alive.
func TestDispatcherWorkflowReadUnixUsesExistingHTTPTimeout(t *testing.T) {
	scope := dispatcherHTTPIntent(t, t.TempDir()).Scope
	type observation struct {
		end     int64
		bounded bool
	}
	seen := make(chan observation, 1)
	client := workflowReadUnixClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel, err := originalCallerContext(r, scope)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer cancel()
		var control callerDeadlineTransport
		if err := json.Unmarshal([]byte(r.Header.Get(callerDeadlineHeader)), &control); err != nil {
			t.Error(err)
		}
		_, bounded := ctx.Deadline()
		var end int64
		if control.Deadline != nil {
			end = control.Deadline.EndNS
		}
		seen <- observation{end, bounded}
		_, _ = w.Write([]byte(`{}`))
	}))
	client.HTTP.Timeout = time.Second
	for _, endpoint := range []string{"/dispatcher/lookup-workflow", "/dispatcher/workflow-status", "/dispatcher/read-workflow-result", "/dispatcher/read-workflow-gates"} {
		for _, shorter := range []bool{false, true} {
			ctx := context.Background()
			ceiling := callerEnd(t, client.HTTP.Timeout)
			cancel := func() {}
			if shorter {
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				ceiling = callerEnd(t, 100*time.Millisecond)
			}
			err := client.callDispatcherWorkflowRead(ctx, endpoint, nil, nil, scope)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			got := <-seen
			if !shorter {
				ceiling = callerEnd(t, client.HTTP.Timeout)
			}
			if !got.bounded || got.end <= 0 || got.end > ceiling {
				t.Fatal("existing transport bound missing or extended", endpoint, shorter, got, ceiling)
			}
		}
	}
}

func TestDispatcherWorkflowReadUnixCancellationAndExpiry(t *testing.T) {
	scope := dispatcherHTTPIntent(t, t.TempDir()).Scope
	entered := make(chan struct{}, 1)
	joined := make(chan struct{}, 1)
	client := workflowReadUnixClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel, err := originalCallerContext(r, scope)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		defer cancel()
		entered <- struct{}{}
		<-ctx.Done()
		joined <- struct{}{}
		w.WriteHeader(http.StatusRequestTimeout)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": ctx.Err().Error()})
	}))
	ctx, cancel := context.WithCancel(callerContext(t, callerEnd(t, 5*time.Second)))
	done := make(chan error, 1)
	go func() { done <- client.callDispatcherWorkflowRead(ctx, "/dispatcher/workflow-status", nil, nil, scope) }()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation not propagated", err)
	}
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("cancelled server handler did not join")
	}
	// An active request must also stop at the existing shorter observation end,
	// independently of the longer ingress marker.
	short, cancelShort := context.WithTimeout(callerContext(t, callerEnd(t, 5*time.Second)), 100*time.Millisecond)
	defer cancelShort()
	go func() {
		done <- client.callDispatcherWorkflowRead(short, "/dispatcher/workflow-status", nil, nil, scope)
	}()
	<-entered
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) && (err == nil || !strings.Contains(err.Error(), "deadline exceeded")) {
		t.Fatal("active observation did not expire", err)
	}
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("expired server handler did not join")
	}
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if err := client.callDispatcherWorkflowRead(expired, "/dispatcher/read-workflow-result", nil, nil, scope); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expired caller reached HTTP", err)
	}
}

func TestDispatcherWorkflowReadActualHTTPScopesAndExpiredCarrier(t *testing.T) {
	server, client, _, workflow, _, ctx := admittedIdentityCapture(t, 30*time.Second)
	pure, err := plugins.InspectDispatchPlanPure(ctx, workflow.BoundIntent())
	if err != nil || !pure.Bound {
		t.Fatal(pure, err)
	}
	workflow.ExpectedPureIdentity = pure.Identity
	plan, bound, source, err := server.captureDispatcherPlan(ctx, workflow.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	workflow.ExpectedIdentity = plan.Identity
	owned, cancel, err := server.identityCaptureContext(ctx, workflow.BoundIntent())
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	run, err := server.Executor.Prepare(owned, workflows.RunRequest{NativePlan: bound, Package: source, Ref: bound.Entry, RequestID: workflow.Intent.Scope.RequestID, Inputs: workflow.Intent.Inputs, SecretRefs: workflow.Intent.SecretRefs})
	if err != nil {
		t.Fatal(err)
	}
	read := plugins.DispatchWorkflowRead{Workflow: workflow, RunID: run.ID}
	for _, endpoint := range []string{"/dispatcher/lookup-workflow", "/dispatcher/workflow-status", "/dispatcher/read-workflow-result", "/dispatcher/read-workflow-gates"} {
		t.Run(strings.TrimPrefix(endpoint, "/dispatcher/"), func(t *testing.T) {
			var input any = read
			if endpoint == "/dispatcher/lookup-workflow" {
				input = workflow
			}
			if err := client.callDispatcherWorkflowRead(ctx, endpoint, input, &map[string]any{}, workflow.Intent.Scope); err != nil {
				t.Fatal("valid bounded read", err)
			}
			// The exact same admitted payload now rejects a foreign private carrier.
			wrong := workflow.Intent.Scope
			wrong.RequestID += "-foreign"
			if err := client.callDispatcherWorkflowRead(ctx, endpoint, input, &map[string]any{}, wrong); err == nil || !strings.Contains(err.Error(), "scope differs") {
				t.Fatal("foreign deadline accepted", err)
			}
			deadline, err := workflows.CaptureCallerDeadline(callerEnd(t, time.Second))
			if err != nil {
				t.Fatal(err)
			}
			deadline.EndNS = 1
			raw, _ := json.Marshal(callerDeadlineTransport{Scope: workflow.Intent.Scope, Deadline: deadline})
			expired := context.WithValue(t.Context(), callerDeadlineTransportKey{}, string(raw))
			if err := client.Call(expired, "POST", endpoint, input, &map[string]any{}); err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
				t.Fatal("expired carrier accepted", err)
			}
			if err := client.callDispatcherWorkflowRead(context.Background(), endpoint, input, &map[string]any{}, workflow.Intent.Scope); err != nil {
				t.Fatal("historical no-end read changed", err)
			}
		})
	}
}

func TestDispatcherWorkflowReadFreshAfterExecutionExpiry(t *testing.T) {
	server, client, _, workflow, _, ctx := admittedIdentityCapture(t, 10*time.Second)
	pure, err := plugins.InspectDispatchPlanPure(ctx, workflow.BoundIntent())
	if err != nil || !pure.Bound {
		t.Fatal(pure, err)
	}
	workflow.ExpectedPureIdentity = pure.Identity
	plan, _, _, err := server.captureDispatcherPlan(ctx, workflow.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	workflow.ExpectedIdentity = plan.Identity
	var root workflows.DispatchProjection
	if err = client.CallDispatcher(ctx, "POST", "/dispatcher/start-workflow", workflow, &root, workflow.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, root.RunID, workflows.RunStatusSucceeded)
	read := plugins.DispatchWorkflowRead{Workflow: workflow, RunID: root.RunID}
	var before workflows.DispatchWorkflowResult
	if err = client.callDispatcherWorkflowRead(ctx, "/dispatcher/read-workflow-result", read, &before, workflow.Intent.Scope); err != nil || !before.Terminal || !before.Succeeded {
		t.Fatal("completed result before expiry", before, err)
	}
	<-ctx.Done()
	fresh, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var found struct {
		Found    bool                          `json:"found"`
		Retained *workflows.DispatchProjection `json:"retained"`
	}
	if err = client.callDispatcherWorkflowRead(fresh, "/dispatcher/lookup-workflow", workflow, &found, workflow.Intent.Scope); err != nil || !found.Found || found.Retained == nil || found.Retained.RunID != root.RunID {
		t.Fatal("fresh completed lookup", found, err)
	}
	var status workflows.DispatchWorkflowStatus
	if err = client.callDispatcherWorkflowRead(fresh, "/dispatcher/workflow-status", read, &status, workflow.Intent.Scope); err != nil || !status.Terminal || !status.Succeeded {
		t.Fatal("fresh completed status", status, err)
	}
	var gates workflows.DispatchGateProjection
	if err = client.callDispatcherWorkflowRead(fresh, "/dispatcher/read-workflow-gates", read, &gates, workflow.Intent.Scope); err != nil || gates.Session == nil || gates.Session.RunID != root.RunID || len(gates.Gates) != 0 {
		t.Fatal("fresh completed gate observation", gates, err)
	}
	var result workflows.DispatchWorkflowResult
	if err = client.callDispatcherWorkflowRead(fresh, "/dispatcher/read-workflow-result", read, &result, workflow.Intent.Scope); err != nil || !reflect.DeepEqual(result, before) {
		t.Fatal("fresh completed result", result, err)
	}
}
