package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestDispatcherWorkflowResultRetainsTypedTruthWithoutStarts(t *testing.T) {
	intent, request := dispatchProtocolFixture(t)
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	result := &workflows.DispatchWorkflowResult{Version: 1, Workflow: sessionFixtureProjection(workflow.BoundIntent()), PlanIdentity: workflow.ExpectedIdentity, Terminal: true, Succeeded: true, Ready: true, Outputs: map[string]any{"complete": false, "provisional": true, "exact": json.Number("9007199254740993")}}
	starts, reads := 0, 0
	bridge, err := newDispatcherBridge(intent.Scope, request, DispatcherOperations{
		StartSession: func(context.Context, DispatchSessionIntent) (*workflows.DispatchProjection, error) {
			starts++
			t.Fatal("result read started work")
			return nil, nil
		},
		WorkflowResult: func(_ context.Context, read DispatchSessionRead) (*workflows.DispatchWorkflowResult, error) {
			reads++
			if read.Session.Provenance() != workflow.BoundIntent().Provenance() {
				t.Fatal("read provenance differs")
			}
			return result, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	read := DispatchWorkflowRead{Workflow: workflow, RunID: result.Workflow.RunID}
	var first []byte
	for range 3 {
		raw, err := bridge.handle(t.Context(), dispatchProtocolCall(t, "read_workflow_result", read))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(raw, []byte(`"complete":false`)) || !bytes.Contains(raw, []byte(`"provisional":true`)) || !bytes.Contains(raw, []byte("9007199254740993")) {
			t.Fatal("typed truth changed", string(raw))
		}
		if first != nil && !bytes.Equal(first, raw) {
			t.Fatal("result read changed")
		}
		first = raw
	}
	if starts != 0 || reads != 3 {
		t.Fatal(starts, reads)
	}
	for _, fault := range []string{"run", "request", "plan", "succeeded", "terminal", "ready", "output-without-ready", "nil", "oversized", "unicode-oversized", "malformed"} {
		t.Run(fault, func(t *testing.T) {
			original := result
			clone := *result
			projection := *result.Workflow
			clone.Workflow = &projection
			result = &clone
			defer func() { result = original }()
			switch fault {
			case "run":
				result.Workflow.RunID = strings.Repeat("b", 32)
			case "request":
				result.Workflow.Provenance.RequestID = "foreign"
			case "plan":
				result.PlanIdentity = strings.Repeat("d", 64)
			case "succeeded":
				result.Succeeded = false
			case "terminal":
				result.Terminal = false
			case "ready":
				result.Outputs = nil
			case "output-without-ready":
				result.Ready = false
			case "nil":
				result = nil
			case "oversized":
				result.Outputs = map[string]any{"large": strings.Repeat("x", 1<<20)}
			case "unicode-oversized":
				result.Outputs = map[string]any{"large": strings.Repeat("😀", (1<<20)/12)}
			case "malformed":
				result.Outputs = map[string]any{"bad": json.RawMessage(`{"bad":`)}
			}
			if raw, err := bridge.handle(t.Context(), dispatchProtocolCall(t, "read_workflow_result", read)); err == nil || len(raw) > 0 {
				t.Fatal("forged/oversized result accepted", fault, err)
			}
		})
	}
	for _, selector := range []string{"job", "step", "output", "path", "session", "runID"} {
		raw, _ := json.Marshal(read)
		var fields map[string]any
		_ = json.Unmarshal(raw, &fields)
		fields[selector] = "forged"
		before := reads
		if _, err := bridge.handle(t.Context(), dispatchProtocolCall(t, "read_workflow_result", fields)); err == nil || reads != before {
			t.Fatal("caller-selected output reached read", selector, err)
		}
	}
	if starts != 0 {
		t.Fatal("rejected read started work", starts)
	}
}

func TestDispatcherWorkflowResultFrameIncludesEnvelopeAtExactLimit(t *testing.T) {
	intent, _ := dispatchProtocolFixture(t)
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	result := &workflows.DispatchWorkflowResult{Version: 1, Workflow: sessionFixtureProjection(workflow.BoundIntent()), PlanIdentity: workflow.ExpectedIdentity, Terminal: true, Succeeded: true, Ready: true, Outputs: map[string]any{"value": ""}}
	frame := func() []byte {
		raw, _ := json.Marshal(struct {
			Kind   string                            `json:"kind"`
			Result *workflows.DispatchWorkflowResult `json:"result"`
		}{"result", result})
		return raw
	}
	result.Outputs["value"] = strings.Repeat("x", (1<<20)-len(frame()))
	if len(frame()) != 1<<20 || result.Validate() != nil {
		t.Fatal("exact frame limit rejected", len(frame()))
	}
	result.Outputs["value"] = result.Outputs["value"].(string) + "x"
	if result.Validate() == nil {
		t.Fatal("protocol envelope did not count toward limit")
	}
}

func TestDispatcherWorkflowResultPythonMethodAndControlledOversize(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root, d := dispatcherFixture(t)
	put(t, root, "host/main.py", `def dispatch(context,engine):
    try:
        return engine.read_workflow_result(workflow={"exact":"binding"},run_id="original")
    except RuntimeError as error:
        return {"error":str(error)}
`)
	writeDispatcherDescriptor(t, root, d)
	captured, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := captured.DispatcherManifest("demo")
	if err != nil {
		t.Fatal(err)
	}
	intent, _ := dispatchProtocolFixture(t)
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	large := &workflows.DispatchWorkflowResult{Version: 1, Workflow: sessionFixtureProjection(workflow.BoundIntent()), PlanIdentity: workflow.ExpectedIdentity, Terminal: true, Succeeded: true, Ready: true, Outputs: map[string]any{"large": strings.Repeat("x", 1<<20)}}
	calls := 0
	for _, oversized := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		raw, err := captured.runDispatcher(ctx, python, "demo", *manifest, json.RawMessage(`{}`), nil, func(_ context.Context, call dispatcherCall) (json.RawMessage, error) {
			calls++
			if call.Operation != "read_workflow_result" || string(call.Payload) != `{"workflow":{"exact":"binding"},"run_id":"original"}` {
				t.Fatal("Python read wire differs", call)
			}
			if oversized {
				return nil, large.Validate()
			}
			return json.RawMessage(`{"ready":true,"outputs":{"complete":false,"provisional":true,"exact":9007199254740993}}`), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if oversized {
			if !bytes.Contains(raw, []byte("oversized enclosing workflow result")) {
				t.Fatal("controlled read error lost", string(raw))
			}
		} else if !bytes.Contains(raw, []byte(`"complete":false`)) || !bytes.Contains(raw, []byte("9007199254740993")) {
			t.Fatal("Python typed truth lost", string(raw))
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestDispatcherWorkflowResultPythonNumericFrameBoundAndFiniteness(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root, descriptor := dispatcherFixture(t)
	put(t, root, "host/main.py", `def dispatch(context,engine):
    try:
        return engine.read_workflow_result(workflow={"exact":"binding"},run_id="original")
    except RuntimeError as error:
        return {"controlled":True,"error":str(error)}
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
	intent, _ := dispatchProtocolFixture(t)
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	for _, control := range []string{"small-exponent", "exact-python-limit", "exponent-over-limit", "array-within-limit", "array-over-limit", "nonfinite"} {
		t.Run(control, func(t *testing.T) {
			result := &workflows.DispatchWorkflowResult{Version: 1, Workflow: sessionFixtureProjection(workflow.BoundIntent()), PlanIdentity: workflow.ExpectedIdentity, Terminal: true, Succeeded: true, Ready: true,
				Outputs: map[string]any{"complete": false, "provisional": true, "exact": json.Number("9007199254740993"), "small": json.Number("1e-7"), "padding": ""}}
			frame := func() []byte {
				raw, err := json.Marshal(struct {
					Kind   string                            `json:"kind"`
					Result *workflows.DispatchWorkflowResult `json:"result"`
				}{"result", result})
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			switch control {
			case "exact-python-limit", "exponent-over-limit":
				// Python writes 1e-07 rather than 1e-7, adding one byte to
				// this otherwise identical complete frame. Do not rewrite it.
				padding := dispatcherFrameLimit - len(frame())
				if control == "exact-python-limit" {
					padding--
				}
				result.Outputs["padding"] = strings.Repeat("x", padding)
			case "array-within-limit", "array-over-limit":
				count := 50000
				if control == "array-over-limit" {
					count = 60000
				}
				numbers := make([]json.Number, count)
				for i := range numbers {
					numbers[i] = "1e15"
				}
				result.Outputs["numbers"] = numbers
			case "nonfinite":
				// Valid finite JSON spelling; Python's float conversion is inf.
				result.Outputs["small"] = json.Number("1e1000")
			}
			if err := result.Validate(); err != nil {
				t.Fatal("Go preflight did not reach the Python boundary", err)
			}
			calls := 0
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			raw, err := captured.runDispatcher(ctx, python, "demo", *manifest, json.RawMessage(`{}`), nil, func(_ context.Context, call dispatcherCall) (json.RawMessage, error) {
				calls++
				if call.Operation != "read_workflow_result" || string(call.Payload) != `{"workflow":{"exact":"binding"},"run_id":"original"}` {
					t.Fatal("Python result read changed its wire binding", call)
				}
				return json.Marshal(result)
			})
			if err != nil || calls != 1 {
				t.Fatal("read failed outside its catchable method boundary", calls, err)
			}
			refused := control == "exponent-over-limit" || control == "array-over-limit" || control == "nonfinite"
			if refused {
				if string(raw) != `{"controlled":true,"error":"invalid or oversized enclosing workflow result"}` {
					t.Fatal("refusal was not caught around the read", string(raw))
				}
				return
			}
			if !bytes.Contains(raw, []byte(`"complete":false`)) || !bytes.Contains(raw, []byte(`"provisional":true`)) || !bytes.Contains(raw, []byte(`"exact":9007199254740993`)) || !bytes.Contains(raw, []byte(`"small":1e-07`)) {
				t.Fatal("Python altered typed application truth", control)
			}
			if control == "exact-python-limit" && len(raw)+len(`{"kind":"result","result":}`) != dispatcherFrameLimit {
				t.Fatal("positive Python boundary was not exact", len(raw))
			}
			if control == "array-within-limit" && bytes.Count(raw, []byte("1000000000000000.0")) != 50000 {
				t.Fatal("numeric array was truncated or changed")
			}
		})
	}
}
