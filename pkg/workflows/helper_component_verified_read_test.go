package workflows

import (
	"context"
	"encoding/json"
	"testing"
)

type helperVerifiedComponentEngine struct {
	*helperSourceCurrentEngine
	inspections      int
	verifiedCapture  *NativePlanCapture
	inspectedCapture *NativePlanCapture
}

func (e *helperVerifiedComponentEngine) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	e.verifiedCapture = capture
	return e.helperSourceCurrentEngine.VerifyNativePlan(ctx, capture, raw, run, snap)
}

func (e *helperVerifiedComponentEngine) InspectNativePlanComponentControls(_ context.Context, capture *NativePlanCapture, _ json.RawMessage, _ HelperComponentSelection) (*NativeComponentControls, error) {
	e.inspections++
	e.inspectedCapture = capture
	return &NativeComponentControls{Status: "unsupported", Reason: "transport_test_no_controls"}, nil
}

func (e *helperVerifiedComponentEngine) InspectNativePlanSelectedComponentControls(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, selected HelperComponentSelection) (*NativeComponentControls, error) {
	return e.InspectNativePlanComponentControls(ctx, capture, raw, selected)
}

func TestHelperComponentUsesOneVerifiedOriginalView(t *testing.T) {
	for _, selectedSkills := range []bool{false, true} {
		t.Run(map[bool]string{false: "baseline", true: "selected"}[selectedSkills], func(t *testing.T) {
			s, store, _, ctx, ac, _ := sourceClosureEndpoint(t, true)
			verifier := &helperIdentityCountingVerifier{NativePlanVerifier: store.currentNativePlanVerifier()}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = verifier
			store.nativePlanMu.Unlock()
			engine := &helperVerifiedComponentEngine{helperSourceCurrentEngine: &helperSourceCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine)}}
			s.executor.Agents = engine
			// Each final/initial owner read keeps independent typed admission (four
			// callbacks), plus the component's fresh two-member family: ten, formerly fourteen.
			for i := 1; i <= 2; i++ {
				got, err := s.inspectHelperComponentMode(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"}, HelperComponentSelection{Workflow: "workflows/main.yml"}, selectedSkills)
				if err != nil || got == nil || verifier.calls != 10*i || engine.inspections != i {
					t.Fatalf("component verified-family callbacks=%d want=%d inspections=%d error=%v", verifier.calls, 10*i, engine.inspections, err)
				}
				if engine.inspectedCapture != engine.verifiedCapture {
					t.Fatal("component restored a second capture instead of consuming its actual verified capture")
				}
			}
		})
	}
}

func TestHelperComponentPreservesCurrentPolicyAndFinalOwnerFence(t *testing.T) {
	for _, injury := range []string{"unchanged-current", "current", "stale-during", "cancel-during", "finalizing-during", "admission-during"} {
		t.Run(injury, func(t *testing.T) {
			s, store, run, ctx, ac, _ := sourceClosureEndpoint(t, true)
			current := &helperSourceCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine), deny: injury == "current"}
			engine := &helperVerifiedComponentEngine{helperSourceCurrentEngine: current}
			s.executor.Agents = engine
			if injury != "current" && injury != "unchanged-current" {
				current.during = func() error {
					var err error
					switch injury {
					case "stale-during":
						_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID)
					case "cancel-during":
						_, err = store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", run.ID)
					case "finalizing-during":
						_, err = store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", run.ID)
					case "admission-during":
						_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", "native-dependency-request")
					}
					return err
				}
			}
			got, err := s.inspectHelperComponent(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"}, HelperComponentSelection{Workflow: "workflows/main.yml"})
			if current.calls == 0 || injury == "unchanged-current" && (err != nil || got == nil || engine.inspections != 1) || injury != "unchanged-current" && (err == nil || got != nil) {
				t.Fatalf("current engine/final ownership not retained: calls=%d inspections=%d proof_present=%v error=%v", current.calls, engine.inspections, got != nil, err)
			}
		})
	}
}
