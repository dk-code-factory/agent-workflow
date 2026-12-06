package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestDispatcherIdentityCaptureClosedTypesAndPurposeIsolation(t *testing.T) {
	intent, request := dispatchProtocolFixture(t)
	intent.Scope.Skill = "dk-pr-iter"
	capture := DispatchIdentityCaptureIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64)}
	if err := capture.BoundIntent().Validate(true); err != nil {
		t.Fatal(err)
	}
	bridge, err := newDispatcherBridge(intent.Scope, request, dispatcherOperations{})
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"lookup_session", "start_session", "inspect_plan", "session_result", "read_gates"} {
		var payload any = capture.BoundIntent()
		if operation == "session_result" || operation == "read_gates" {
			payload = DispatchSessionRead{Session: capture.BoundIntent(), RunID: strings.Repeat("a", 32)}
		}
		if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, operation, payload)); err == nil {
			t.Fatal("native operation borrowed helper purpose", operation)
		}
	}
	raw, _ := json.Marshal(capture)
	for _, key := range []string{"purpose", "correlation_key", "native_role", "result_job", "result_step", "result_workflow", "capture_identity", "Intent", "ExpectedIdentity", "caller_deadline"} {
		var object map[string]any
		_ = json.Unmarshal(raw, &object)
		object[key] = "injected"
		injected, _ := json.Marshal(object)
		var decoded DispatchIdentityCaptureIntent
		if json.Unmarshal(injected, &decoded) == nil {
			t.Fatal("capture accepted extra/aliased field", key)
		}
	}
	bound := capture.BoundIntent()
	bound.CaptureIdentity = strings.Repeat("f", 64)
	if bound.Validate(true) == nil {
		t.Fatal("subsidiary accepted workflow capture join")
	}
	bound = capture.BoundIntent()
	bound.CorrelationKey = "other"
	if bound.Validate(true) == nil {
		t.Fatal("capture allowed arbitrary correlation")
	}
	bound = capture.BoundIntent()
	bound.Intent.Scope.Skill = "other"
	if bound.Validate(true) == nil {
		t.Fatal("capture escaped original Iter scope")
	}
}

func TestDispatcherWorkflowCaptureJoinIsPartOfOneShotReservation(t *testing.T) {
	intent, _ := dispatchProtocolFixture(t)
	intent.Scope.Skill = "dk-pr-iter"
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64), CaptureIdentity: strings.Repeat("a", 64)}
	bound := workflow.BoundIntent()
	roundtrip, err := bound.WorkflowIntent()
	if err != nil || roundtrip.CaptureIdentity != workflow.CaptureIdentity {
		t.Fatal("workflow lost typed join", roundtrip, err)
	}
	dir := t.TempDir()
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = ReserveDispatchSessionStart(dir, "admission", bound); err != nil {
		t.Fatal(err)
	}
	bound.CaptureIdentity = strings.Repeat("b", 64)
	if err = ReserveDispatchSessionStart(dir, "admission", bound); err == nil || !strings.Contains(err.Error(), "different bound content") {
		t.Fatal("durable workflow reservation lost join", err)
	}
}

// This is a wire test, separate from configured controller execution tests.
// Python cannot smuggle another protocol operation through a renamed method.
func TestDispatcherIdentityCapturePythonWire(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := dispatcherFixture(t)
	put(t, root, "host/main.py", `def dispatch(context, engine):
    capture = {"intent": {"fixture": "original"}}
    for operation in (engine.inspect_identity_capture_pure_v1, engine.inspect_identity_capture, engine.lookup_identity_capture, engine.start_identity_capture):
        assert operation(capture=capture) == {"ok": True}
    assert engine.read_identity_capture_result(capture=capture, run_id="original-run") == {"ok": True}
    return {"calls": 5}
`)
	p, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := p.DispatcherManifest("demo")
	if err != nil {
		t.Fatal(err)
	}
	operations := []string{"inspect_identity_capture_pure_v1", "inspect_identity_capture", "lookup_identity_capture", "start_identity_capture", "read_identity_capture_result"}
	calls := 0
	var diagnostic bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := p.runDispatcher(ctx, python, "demo", *manifest, json.RawMessage(`{}`), &diagnostic, func(_ context.Context, call dispatcherCall) (json.RawMessage, error) {
		if calls >= len(operations) || call.Version != 1 || call.Operation != operations[calls] {
			return nil, fmt.Errorf("wrong capture operation: %s", call.Operation)
		}
		want := `{"intent":{"fixture":"original"}}`
		if calls == 4 {
			want = `{"capture":{"intent":{"fixture":"original"}},"run_id":"original-run"}`
		}
		if string(call.Payload) != want {
			return nil, fmt.Errorf("wrong capture payload: %s", call.Payload)
		}
		calls++
		return json.RawMessage(`{"ok":true}`), nil
	})
	if err != nil || calls != 5 || string(result) != `{"calls":5}` {
		t.Fatal(string(result), calls, err, diagnostic.String())
	}
}
