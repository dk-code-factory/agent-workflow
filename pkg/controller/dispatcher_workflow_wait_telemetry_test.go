package controller

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// The actual stock Runner verifies freshly admitted captured sources. The
// existing deterministic container boundary only supplies the original helper
// result during setup; it does not replace any verification method. Stop that
// controller before observation so the only writer under measurement is the
// ordinary local invocation journal API below. No provider/container is started.
func TestWorkflowWaitCustomBoundaryTerminalNotStarvedByLocalInvocationTelemetry(t *testing.T) {
	runWaitTelemetry(t, false)
}

func TestWorkflowWaitStockNilBoundaryTerminalNotStarvedByLocalInvocationTelemetry(t *testing.T) {
	runWaitTelemetry(t, true)
}

type waitTelemetryRunnerWrapper struct{ *clirunner.Runner }

// Observe only the final context check reached AFTER a complete authenticated
// status proof. A callback supplies a deterministic write between the
// proof's two markers. The context delegates Err/Deadline/Done to its original
// parent and cannot return status or replace any production boundary.
type waitTelemetryProofContext struct {
	context.Context
	completed  atomic.Int64
	afterProof func()
}

func (c *waitTelemetryProofContext) Err() error {
	err := c.Context.Err()
	if err == nil {
		var pcs [4]uintptr
		n := runtime.Callers(2, pcs[:])
		frame, _ := runtime.CallersFrames(pcs[:n]).Next()
		if frame.Function == "github.com/dk-code-factory/agent-workflow/pkg/workflows.(*Executor).ReadDispatcherWorkflowStatus" {
			c.completed.Add(1)
			if c.afterProof != nil {
				c.afterProof()
			}
		}
	}
	return c.Context.Err()
}

func TestWorkflowWaitRunnerWrapperTerminalNotStarvedByLocalInvocationTelemetry(t *testing.T) {
	runWaitTelemetry(t, true, true)
}

func runWaitTelemetry(t *testing.T, stock bool, wrapper ...bool) {
	requirePureTestIdentity(t)
	workspace := sessionWorkspace(t)
	var workflow plugins.DispatchWorkflowIntent
	var server *Server
	var client *Client
	var stop func()
	if stock {
		installed := installedSessionPackage(t, "", `on: {workflow_call: {inputs: {mode: {type: string, required: true}}}}
jobs:
  main:
    steps:
    - id: original
      shell: sh
      run: printf completed
`)
		captured, err := plugins.Capture(installed)
		if err != nil {
			t.Fatal(err)
		}
		host, err := captured.DispatcherManifest("task")
		if err != nil {
			t.Fatal(err)
		}
		request := sha256.Sum256([]byte(`{"mode":"original"}`))
		scope := plugins.DispatchScope{Version: 1, RequestID: "wait-telemetry", RequestDigest: hex.EncodeToString(request[:]), Skill: "task", Workspace: workspace, OriginalRoot: installed, OriginalDigest: captured.Digest(), HostDigest: host.Digest()}
		workflow = plugins.DispatchWorkflowIntent{Intent: plugins.DispatchIntent{Scope: scope, DerivedRoot: installed, DerivedDigest: captured.Digest(), Inputs: map[string]any{"mode": "original"}}}
		server, client, stop = startSessionController(t, workspace)
		if server.Executor.Boundary != nil {
			t.Fatal("stock fixture has custom boundary")
		}
	} else {
		_, workflow = identityCaptureIntents(t, workspace)
		server, client, stop = startSessionController(t, workspace, &identityCaptureBoundary{})
	}
	ctx := callerContext(t, callerEnd(t, 10*time.Second))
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
	stop()
	store, err := workflows.OpenSQLite(server.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	actual := *server.Executor
	if _, ok := actual.Agents.(*clirunner.Runner); !ok {
		t.Fatalf("verification is not the stock actual Runner: %T", actual.Agents)
	}
	wrapped := len(wrapper) == 1 && wrapper[0]
	if wrapped {
		actual.Agents = &waitTelemetryRunnerWrapper{actual.Agents.(*clirunner.Runner)}
	}
	actual.Store = store
	actual.Workers = &workflows.WorkerManager{Store: store, Slots: actual.Slots, Limits: server.Executor.Workers.Limits}
	if err = actual.ConfigureNativePlanVerification(); err != nil {
		t.Fatal(err)
	}
	reader := &Server{Dir: server.Dir, Store: store, Executor: &actual}
	expected, err := reader.dispatcherWorkflowReadExpected(t.Context(), workflow.BoundIntent())
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := actual.ReadVerifiedRun(t.Context(), root.RunID)
	if err != nil || run.Status != workflows.RunStatusSucceeded {
		t.Fatal(run, err)
	}
	// Seed only an already-cleaned telemetry row before either observation.
	// Its later writes use the STORE'S connection, not this closed setup one.
	telemetry := runtimeexec.Record{ID: "terminal-wait-telemetry", RunID: run.ID, Generation: run.Generation, State: "cleaned"}
	raw, err := json.Marshal(telemetry)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(store.Dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, seedErr := db.ExecContext(t.Context(), "INSERT INTO invocations(id,run_id,generation,state,record,updated) VALUES(?,?,?,?,?,0)", telemetry.ID, telemetry.RunID, telemetry.Generation, telemetry.State, raw)
	closeErr := db.Close()
	if seedErr != nil || closeErr != nil {
		t.Fatal(seedErr, closeErr)
	}
	positive, positiveCancel := context.WithTimeout(t.Context(), 2*time.Second)
	baseline, err := actual.WaitDispatcherWorkflowRead(positive, root.RunID, expected)
	positiveCancel()
	if err != nil || baseline == nil || !baseline.Terminal || !baseline.Succeeded {
		t.Fatal("stable captured terminal did not pass authentic proof", baseline, err)
	}
	before := waitTelemetryUnchangedTables(t, store.Dir)
	waitCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var writes atomic.Int64
	ready := make(chan struct{})
	joined := make(chan error, 1)
	go func() {
		for {
			if err := store.UpdateInvocation(waitCtx, telemetry); err != nil {
				joined <- err
				return
			}
			if writes.Add(1) == 2 {
				close(ready)
			}
			runtime.Gosched()
		}
	}()
	select {
	case <-ready:
	case err := <-joined:
		t.Fatal("telemetry writer never became ready", err)
	case <-waitCtx.Done():
		t.Fatal("telemetry writer readiness expired", <-joined)
	}
	started := time.Now()
	observed := &waitTelemetryProofContext{Context: waitCtx}
	var proofWriteErr error
	var proofWrites int
	observed.afterProof = func() {
		if err := store.UpdateInvocation(waitCtx, telemetry); err == nil {
			proofWrites++
		} else if waitCtx.Err() == nil {
			proofWriteErr = err
			cancel()
		}
	}
	value, waitErr := actual.WaitDispatcherWorkflowRead(observed, root.RunID, expected)
	elapsed := time.Since(started)
	cancel()
	writerErr := <-joined
	if proofWriteErr != nil {
		t.Fatal("deterministic proof-boundary telemetry write failed", proofWriteErr)
	}
	if !errors.Is(writerErr, context.Canceled) && !errors.Is(writerErr, context.DeadlineExceeded) {
		t.Fatal("telemetry writer failed unexpectedly", writerErr)
	}
	if proofWrites == 0 {
		t.Fatal("no telemetry write occurred between proof markers")
	}
	if writes.Load() < 2 {
		t.Fatal("no repeated local telemetry writes were observed", writes.Load())
	}
	after := waitTelemetryUnchangedTables(t, store.Dir)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("a non-telemetry table changed while waiting", before, after)
	}
	finalCtx, finalCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer finalCancel()
	final, finalErr := actual.WaitDispatcherWorkflowRead(finalCtx, root.RunID, expected)
	if finalErr != nil || !reflect.DeepEqual(final, baseline) {
		t.Fatal("actual terminal proof changed after telemetry stopped", final, finalErr)
	}
	t.Logf("stockRunner=%T localInvocationWrites=%d unchangedOtherTables=%d completedFullProofs=%d waitWall=%s waitError=%v", actual.Agents, writes.Load(), len(before), observed.completed.Load(), elapsed, waitErr)
	if waitErr != nil || !reflect.DeepEqual(value, baseline) || observed.completed.Load() != 1 {
		t.Fatal("local telemetry starved an unchanged authentic terminal observation", value, waitErr)
	}
}

// This test-only owned database witness compares ALL other table contents, not
// just an assumed production read set. It is not an authority or cache.
func waitTelemetryUnchangedTables(t *testing.T, dir string) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type='table' AND name!='invocations' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, name := range names {
		rows, err = db.QueryContext(t.Context(), `SELECT * FROM "`+strings.ReplaceAll(name, `"`, `""`)+`" ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var data [][]any
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err = rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			for i, v := range values {
				if b, ok := v.([]byte); ok {
					values[i] = append([]byte(nil), b...)
				}
			}
			data = append(data, values)
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = fmt.Sprintf("%x", sha256.Sum256(b))
	}
	return out
}
