package plugins

import (
	"context"
	"encoding/json"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"strings"
	"testing"
	"time"
)

func TestDispatcherWorkflowWaitClosedTypedWire(t *testing.T) {
	intent, request := dispatchProtocolFixture(t)
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	calls := 0
	bridge, err := newDispatcherBridge(intent.Scope, request, DispatcherOperations{WaitWorkflowStatus: func(ctx context.Context, read DispatchSessionRead) (*workflows.DispatchWorkflowStatus, error) {
		calls++
		if read.Session.Provenance() != workflow.BoundIntent().Provenance() {
			t.Fatal("wait changed original scope")
		}
		return &workflows.DispatchWorkflowStatus{Version: 1, Workflow: sessionFixtureProjection(read.Session), PlanIdentity: read.Session.ExpectedIdentity, Terminal: true, Succeeded: true}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	read := DispatchWorkflowRead{Workflow: workflow, RunID: strings.Repeat("a", 32)}
	for _, key := range []string{"duration", "timeout", "since", "cursor", "end_ns"} {
		raw, _ := json.Marshal(read)
		var value map[string]any
		_ = json.Unmarshal(raw, &value)
		value[key] = 1
		if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "wait_workflow_status", value)); err == nil {
			t.Fatal("wait accepted option", key)
		}
	}
	// Projection fixture uses this fixed original run identifier.
	read.RunID = sessionFixtureProjection(workflow.BoundIntent()).RunID
	if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "wait_workflow_status", read)); err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
}
func TestDispatcherWorkflowWaitObservationDeadlineCompatibility(t *testing.T) {
	intent, _ := dispatchProtocolFixture(t)
	if d, err := CaptureDispatcherStatusWaitDeadline(t.Context(), intent.Scope); err != nil || d != nil {
		t.Fatal("no deadline minted", d, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	d, err := CaptureDispatcherStatusWaitDeadline(ctx, intent.Scope)
	if err != nil || d == nil {
		t.Fatal(d, err)
	}
	if _, cancel, err := workflows.WithOriginalCallerDeadline(ctx, d); err != nil {
		t.Fatal(err)
	} else {
		cancel()
	}
	expired, stop := context.WithCancel(ctx)
	stop()
	if _, err = CaptureDispatcherStatusWaitDeadline(expired, intent.Scope); err == nil {
		t.Fatal("canceled observation carrier created")
	}
}
