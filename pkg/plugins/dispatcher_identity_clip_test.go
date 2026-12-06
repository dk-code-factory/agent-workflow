package plugins

import (
	"context"
	"encoding/json"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"strings"
	"testing"
	"time"
)

func identityClipResult(t *testing.T, i DispatchSessionIntent, duration time.Duration) *workflows.DispatchIdentityCaptureResult {
	t.Helper()
	tick, err := dispatcherMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	deadline, err := workflows.CaptureCallerDeadline(tick + int64(duration))
	if err != nil {
		t.Fatal(err)
	}
	return &workflows.DispatchIdentityCaptureResult{Version: 1, ExecutionAuthority: "none", CallerDeadline: deadline, Capture: sessionFixtureProjection(i), PlanIdentity: i.ExpectedIdentity, Terminal: true, Succeeded: true, Ready: true, Outputs: map[string]any{"identity": map[string]any{"original": true}}}
}

func TestDispatcherIdentityClipOnlyValidatedReadyCapture(t *testing.T) {
	for _, injury := range []string{"positive", "foreign-scope", "foreign-plan", "foreign-run", "not-ready", "stale-owner"} {
		t.Run(injury, func(t *testing.T) {
			intent, request := dispatchProtocolFixture(t)
			intent.Scope.Skill = "dk-pr-iter"
			capture := DispatchIdentityCaptureIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64)}
			result := identityClipResult(t, capture.BoundIntent(), time.Second)
			if injury == "foreign-scope" {
				result.Capture.Provenance.RequestDigest = strings.Repeat("f", 64)
			}
			if injury == "foreign-plan" {
				result.PlanIdentity = strings.Repeat("f", 64)
			}
			if injury == "foreign-run" {
				result.Capture.RunID = strings.Repeat("b", 32)
			}
			if injury == "not-ready" {
				result.Ready = false
				result.Outputs = nil
			}
			bridge, err := newDispatcherBridge(intent.Scope, request, DispatcherOperations{IdentityCaptureResult: func(context.Context, DispatchSessionRead) (*workflows.DispatchIdentityCaptureResult, error) {
				if injury == "stale-owner" {
					return nil, workflows.ErrActionIntegrity
				}
				return result, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer bridge.closeIdentityClip()
			read := DispatchIdentityCaptureRead{Capture: capture, RunID: sessionFixtureProjection(capture.BoundIntent()).RunID}
			_, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "read_identity_capture_result", read))
			installed := bridge.identityClip != nil && bridge.identityClip.budget != nil
			if injury == "positive" {
				if err != nil || !installed {
					t.Fatal(installed, err)
				}
			} else if injury == "not-ready" {
				if err != nil || installed {
					t.Fatal(installed, err)
				}
			} else if err == nil || installed {
				t.Fatal("unverified result installed budget", injury, installed, err)
			}
		})
	}
}

func TestDispatcherIdentityClipCannotExtendAndClipsEverySemanticCall(t *testing.T) {
	intent, request := dispatchProtocolFixture(t)
	intent.Scope.Skill = "dk-pr-iter"
	i := DispatchIdentityCaptureIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64)}.BoundIntent()
	calls := 0
	bridge, err := newDispatcherBridge(intent.Scope, request, DispatcherOperations{InspectPlan: func(ctx context.Context, _ DispatchSessionIntent) (*DispatchPlanEvidence, error) {
		calls++
		end, ok := ctx.Deadline()
		if !ok || time.Until(end) > 500*time.Millisecond {
			t.Fatal("semantic callback lacks authentic clip")
		}
		return &DispatchPlanEvidence{Version: 1}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.closeIdentityClip()
	first := identityClipResult(t, i, 400*time.Millisecond)
	if err = bridge.retainIdentityClip(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	later := identityClipResult(t, i, time.Minute)
	if err = bridge.retainIdentityClip(t.Context(), later); err != nil || bridge.identityClip.budget.EndNS != first.CallerDeadline.EndNS {
		t.Fatal("later result renewed budget", err)
	}
	payload := DispatchSessionIntent{Intent: intent, CorrelationKey: "semantic-original", Purpose: "validation", ResultWorkflow: "workflows/main.yml", ResultJob: "main", ResultStep: "native"}
	bounded, release, err := bridge.identityClipContext(t.Context(), "inspect_plan")
	if err != nil {
		t.Fatal(err)
	}
	_, err = bridge.ops.InspectPlan(bounded, payload)
	release()
	if err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
	<-time.After(450 * time.Millisecond)
	if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "inspect_plan", payload)); err == nil || calls != 1 {
		t.Fatal("expired budget admitted semantic work", calls, err)
	}
	// Completed capture observation is explicitly allowed after execution expiry.
	ctx, cancel, err := bridge.identityClipContext(t.Context(), "read_identity_capture_result")
	if err != nil || ctx.Err() != nil {
		t.Fatal(err)
	}
	cancel()
	for _, operation := range []string{"inspect_workflow", "inspect_workflow_pure_v1", "start_workflow", "inspect_plan", "start_session", "package_identity"} {
		if _, cancel, err = bridge.identityClipContext(t.Context(), operation); err == nil {
			cancel()
			t.Fatal("expired budget admitted operation", operation)
		}
	}
}

func TestDispatcherIdentityClipRuntimeTimerAndCleanup(t *testing.T) {
	for _, control := range []string{"deadline", "outer-cancel", "cleanup", "tighter-result", "expired-ready"} {
		t.Run(control, func(t *testing.T) {
			intent, request := dispatchProtocolFixture(t)
			intent.Scope.Skill = "dk-pr-iter"
			i := DispatchIdentityCaptureIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64)}.BoundIntent()
			bridge, err := newDispatcherBridge(intent.Scope, request, DispatcherOperations{})
			if err != nil {
				t.Fatal(err)
			}
			runtime, cancel := context.WithCancel(t.Context())
			defer cancel()
			bridge.ownIdentityClipRuntime(runtime, cancel)
			defer bridge.closeIdentityClip()
			duration := 200 * time.Millisecond
			if control == "tighter-result" {
				duration = time.Minute
			}
			result := identityClipResult(t, i, duration)
			if control == "expired-ready" {
				result.CallerDeadline.EndNS = 1
			}
			if err = bridge.retainIdentityClip(runtime, result); err != nil {
				t.Fatal(err)
			}
			switch control {
			case "outer-cancel":
				cancel()
			case "cleanup":
				bridge.closeIdentityClip()
				select {
				case <-runtime.Done():
					t.Fatal("cleanup canceled unrelated remaining lifetime")
				case <-time.After(250 * time.Millisecond):
				}
				return
			case "tighter-result":
				if err = bridge.retainIdentityClip(runtime, identityClipResult(t, i, 100*time.Millisecond)); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-runtime.Done():
			case <-time.After(time.Second):
				t.Fatal("authenticated runtime end did not cancel")
			}
		})
	}
}

func TestDispatcherIdentityClipResultShapeUnchanged(t *testing.T) {
	intent, _ := dispatchProtocolFixture(t)
	intent.Scope.Skill = "dk-pr-iter"
	result := identityClipResult(t, DispatchIdentityCaptureIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64)}.BoundIntent(), time.Second)
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if len(fields) != 9 || fields["caller_deadline"] == nil || fields["outputs"] == nil {
		t.Fatal(string(raw))
	}
}
