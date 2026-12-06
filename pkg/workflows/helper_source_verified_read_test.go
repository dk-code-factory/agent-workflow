package workflows

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

func TestHelperSourceClosureUsesOneVerifiedOriginalView(t *testing.T) {
	s, store, _, ctx, ac, _ := sourceClosureEndpoint(t, true)
	verifier := &helperIdentityCountingVerifier{NativePlanVerifier: store.currentNativePlanVerifier()}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = verifier
	store.nativePlanMu.Unlock()
	for i := 1; i <= 2; i++ {
		got, err := s.readHelperSourceClosure(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"})
		// Each owner read shares one original/root family pass, retaining the
		// independent admission pass (four callbacks). Source adds two more.
		// Previously these same independent reads required fourteen callbacks.
		if err != nil || got == nil || verifier.calls != 10*i {
			t.Fatalf("source verified-family callbacks=%d want=%d error=%v", verifier.calls, 10*i, err)
		}
	}
}

type helperSourceCurrentEngine struct {
	AgentRunner
	NativePlanEngine
	deny   bool
	during func() error
	calls  int
}

func (e *helperSourceCurrentEngine) NativePlanControls(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage) (NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	if e.deny {
		return NativePlanStructuralControls{}, nil, runtimeexec.Policy{}, nativePlanInvalid()
	}
	return e.NativePlanEngine.NativePlanControls(ctx, capture, raw)
}

func (e *helperSourceCurrentEngine) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	e.calls++
	if e.deny {
		return nativePlanInvalid()
	}
	err := e.NativePlanEngine.VerifyNativePlan(ctx, capture, raw, run, snap)
	if err == nil && e.during != nil {
		err = e.during()
		e.during = nil
	}
	return err
}

func TestHelperSourceClosurePreservesCurrentPolicyAndFinalOwnerFence(t *testing.T) {
	for _, injury := range []string{"unchanged-current", "current", "stale-during", "cancel-during", "finalizing-during", "admission-during"} {
		t.Run(injury, func(t *testing.T) {
			s, store, run, ctx, ac, _ := sourceClosureEndpoint(t, true)
			original := s.executor.Agents.(NativePlanEngine)
			current := &helperSourceCurrentEngine{AgentRunner: s.executor.Agents, NativePlanEngine: original, deny: injury == "current"}
			s.executor.Agents = current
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
			got, err := s.readHelperSourceClosure(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"})
			if current.calls == 0 || injury == "unchanged-current" && (err != nil || got == nil) || injury != "unchanged-current" && (err == nil || got != nil) {
				t.Fatalf("current engine/final ownership not retained: calls=%d proof_present=%v error=%v", current.calls, got != nil, err)
			}
		})
	}
}
