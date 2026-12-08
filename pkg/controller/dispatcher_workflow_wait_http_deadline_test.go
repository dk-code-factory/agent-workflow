//go:build linux

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/testutil"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Exercise the authenticated production handler on a real private Unix socket.
// Only the outer HTTP write timeout is scaled. The admitted workflow waits for
// an actual public input answer, without a provider, container, custom verifier,
// hand-written plan/projection, SQL mutation or delayed response middleware.
func TestDispatcherWorkflowWaitHTTPWriteDeadlinePreservesOriginalCaller(t *testing.T) {
	requirePureTestIdentity(t)
	workspace := sessionWorkspace(t)
	installed := installedSessionPackage(t, "", `on:
  workflow_call:
    inputs:
      mode: {type: string, required: true}
jobs:
  original:
    steps:
    - id: question
      uses: input/wait
      with:
        prompt: Which original configuration?
        evidence-id: http-wait-original-question
        payload: {options: [one, two]}
`)
	captured, err := plugins.Capture(installed)
	if err != nil {
		t.Fatal(err)
	}
	host, err := captured.DispatcherManifest("task")
	if err != nil {
		t.Fatal(err)
	}
	request := sha256.Sum256([]byte(`{"mode":"clarification"}`))
	scope := plugins.DispatchScope{Version: 1, RequestID: "workflow-http-write-deadline", RequestDigest: hex.EncodeToString(request[:]), Skill: "task", Workspace: workspace, OriginalRoot: installed, OriginalDigest: captured.Digest(), HostDigest: host.Digest()}
	workflow := plugins.DispatchWorkflowIntent{Intent: plugins.DispatchIntent{Scope: scope, DerivedRoot: installed, DerivedDigest: captured.Digest(), Inputs: map[string]any{"mode": "clarification"}}}
	server, client, _ := startSessionController(t, workspace)
	if server.Executor.Boundary != nil {
		t.Fatal("fixture acquired a custom execution/verification boundary")
	}
	originalEnd := callerEnd(t, 10*time.Second)
	ctx := callerContext(t, originalEnd)
	pure, err := plugins.InspectDispatchPlanPure(ctx, workflow.BoundIntent())
	if err != nil || !pure.Bound {
		t.Fatal("original pure admission", pure, err)
	}
	workflow.ExpectedPureIdentity = pure.Identity
	plan, _, _, err := server.captureDispatcherPlan(ctx, workflow.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal("original configured admission", plan, err)
	}
	workflow.ExpectedIdentity = plan.Identity
	var root workflows.DispatchProjection
	if err = client.CallDispatcher(ctx, "POST", "/dispatcher/start-workflow", workflow, &root, scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, root.RunID, workflows.RunStatusWaiting)
	read := plugins.DispatchWorkflowRead{Workflow: workflow, RunID: root.RunID}
	var gates workflows.DispatchGateProjection
	if err = client.CallDispatcher(ctx, "POST", "/dispatcher/read-workflow-gates", read, &gates, scope); err != nil || gates.Session == nil || gates.Session.RunID != root.RunID || gates.PlanIdentity != workflow.ExpectedIdentity || len(gates.Gates) != 1 || gates.Gates[0].State != "pending" || gates.Gates[0].EvidenceID != "http-wait-original-question" {
		t.Fatal("original pending gate", gates, err)
	}

	const writeBound = 50 * time.Millisecond
	const answerDelay = 200 * time.Millisecond
	socket := filepath.Join(testutil.SocketDir(t), "wait.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(socket, 0600); err != nil {
		listener.Close()
		t.Fatal(err)
	}
	info, err := os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		listener.Close()
		t.Fatal("private owned socket", info, err)
	}
	entered := make(chan callerDeadlineTransport, 1)
	handlerDone := make(chan struct{}, 1)
	bounded := &http.Server{WriteTimeout: writeBound, ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dispatcher/wait-workflow-status" {
			http.NotFound(w, r)
			return
		}
		var control callerDeadlineTransport
		if err := json.Unmarshal([]byte(r.Header.Get(callerDeadlineHeader)), &control); err != nil {
			t.Error(err)
		}
		entered <- control
		defer func() { handlerDone <- struct{}{} }()
		server.handle(w, r)
	})}
	serveDone := make(chan error, 1)
	go func() { serveDone <- bounded.Serve(listener) }()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	t.Cleanup(func() {
		_ = bounded.Close()
		if err := <-serveDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
		transport.CloseIdleConnections()
	})
	waitClient := &Client{Dir: server.Dir, HTTP: &http.Client{Transport: transport}}
	type outcome struct {
		status workflows.DispatchWorkflowStatus
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		var result workflows.DispatchWorkflowStatus
		err := waitClient.CallDispatcher(ctx, "POST", "/dispatcher/wait-workflow-status", read, &result, scope)
		done <- outcome{result, err}
	}()
	var control callerDeadlineTransport
	select {
	case control = <-entered:
	case <-ctx.Done():
		t.Fatal("typed wait never entered", ctx.Err())
	}
	if control.Scope != scope || control.Deadline == nil || control.Deadline.EndNS != originalEnd {
		t.Fatal("wait changed or lost original authenticated deadline", control, originalEnd)
	}
	select {
	case result := <-done:
		t.Fatal("wait returned before the real original answer", result)
	case <-time.After(answerDelay):
	case <-ctx.Done():
		t.Fatal("caller expired before scheduled answer", ctx.Err())
	}
	answer := workflows.ExternalInputAnswer{AnswerID: "http-wait-original-answer", EvidenceID: "http-wait-original-question", Value: json.RawMessage(`"one"`)}
	var accepted workflows.ExternalInputGate
	if err := client.Call(ctx, "POST", fmt.Sprintf("/runs/%s/inputs/%s/answer", root.RunID, gates.Gates[0].ID), answer, &accepted); err != nil || accepted.ID != gates.Gates[0].ID || accepted.OriginID != root.RunID || accepted.Answer == nil || accepted.Answer.AnswerID != answer.AnswerID {
		t.Fatal("actual original answer refused", accepted, err)
	}
	awaitDispatcherSessionStatus(t, client, root.RunID, workflows.RunStatusSucceeded)
	var result outcome
	select {
	case result = <-done:
	case <-ctx.Done():
		t.Fatal("wait did not return before original end", ctx.Err())
	}
	select {
	case <-handlerDone:
	case <-ctx.Done():
		t.Fatal("authenticated handler did not join", ctx.Err())
	}
	if ctx.Err() != nil {
		t.Fatal("original caller expired", ctx.Err())
	}
	// A fresh read through the original owned controller proves that the actual
	// admitted root completed; neither the handler nor the test supplies status.
	var fresh workflows.DispatchWorkflowStatus
	if err := client.CallDispatcher(ctx, "POST", "/dispatcher/workflow-status", read, &fresh, scope); err != nil || !fresh.Terminal || !fresh.Succeeded || fresh.Workflow.RunID != root.RunID || fresh.PlanIdentity != workflow.ExpectedIdentity {
		t.Fatal("actual completed original root", fresh, err)
	}
	if result.err != nil {
		t.Fatalf("authenticated wait lost legitimate completion after HTTP write bound %s but before original caller end (actual error %T: %v; EOF=%v)", writeBound, result.err, result.err, strings.Contains(result.err.Error(), "EOF"))
	}
	// A status wait may return the genuine intermediate Running change rather
	// than the later terminal value; both still require the complete original
	// plan/package/provenance, and only the actual terminal value may claim it.
	status := result.status.Workflow.Status
	if status != workflows.RunStatusQueued && status != workflows.RunStatusRunning && status != workflows.RunStatusSucceeded {
		t.Fatal("wait did not observe a legitimate changed original status", result.status)
	}
	terminal := status == workflows.RunStatusSucceeded
	if result.status.Terminal != terminal || result.status.Succeeded != terminal || result.status.Workflow.RunID != root.RunID || result.status.PlanIdentity != workflow.ExpectedIdentity || !workflows.JSONValuesEqual(result.status.Workflow.Package, fresh.Workflow.Package) || !workflows.JSONValuesEqual(result.status.Workflow.Provenance, fresh.Workflow.Provenance) {
		t.Fatal("wait did not preserve full original completion binding", result.status, fresh)
	}
}
