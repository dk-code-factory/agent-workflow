package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
)

// DispatchEntryPlanIntent selects a declared skill name for inspection only.
// Intent.Scope always remains the original host invocation's scope. There is no
// conversion to an execution intent and no result coordinate or start operation.
type DispatchEntryPlanIntent struct {
	Intent           DispatchIntent `json:"intent"`
	Entry            string         `json:"entry"`
	NativeRole       string         `json:"native_role,omitempty"`
	ExpectedIdentity string         `json:"expected_identity,omitempty"`
}

// DispatchEntryPlanEvidence binds caller provenance and inspected target in a
// separate proof domain. Plan.Identity is deliberately empty: this operation
// supplies no identity accepted by existing execution APIs.
type DispatchEntryPlanEvidence struct {
	Version       int                       `json:"version"`
	Kind          string                    `json:"kind"`
	Identity      string                    `json:"identity,omitempty"`
	Status        string                    `json:"status"`
	CallerDigest  string                    `json:"caller_digest"`
	CallerSkill   string                    `json:"caller_skill"`
	Entry         string                    `json:"entry"`
	TargetDigest  string                    `json:"target_digest"`
	CatalogDigest string                    `json:"catalog_digest"`
	Plan          *DispatchPurePlanEvidence `json:"plan"`
}

func entryPlanDigest(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(append([]byte("dispatcher-entry-plan-pure-v1\x00"), raw...))
	return hex.EncodeToString(sum[:])
}

func (i *DispatchEntryPlanIntent) UnmarshalJSON(raw []byte) error {
	type wire DispatchEntryPlanIntent
	var value wire
	if err := decodeDispatchPayload(raw, &value); err != nil {
		return err
	}
	if err := workflowFields(raw, "intent", "entry", "native_role", "expected_identity"); err != nil {
		return err
	}
	// Reuse the established exact nested intent/scope field contract.
	nested, _ := json.Marshal(map[string]any{"intent": json.RawMessage(rawIntent(raw))})
	var workflow DispatchWorkflowIntent
	if err := json.Unmarshal(nested, &workflow); err != nil {
		return err
	}
	*i = DispatchEntryPlanIntent(value)
	return nil
}

func rawIntent(raw []byte) json.RawMessage {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if fields["intent"] == nil {
		return json.RawMessage(`null`)
	}
	return fields["intent"]
}

// InspectDispatchEntryPlanPure independently captures both full packages and
// workspace assets. Only the selected structural envelope lacks dispatch/start
// provenance; the unchanged caller scope is bound separately in the proof.
func InspectDispatchEntryPlanPure(ctx context.Context, i DispatchEntryPlanIntent) (*DispatchEntryPlanEvidence, error) {
	if !identity.MatchString(i.Entry) || i.ExpectedIdentity != "" && !dispatchDigest(i.ExpectedIdentity) {
		return nil, fmt.Errorf("invalid dispatcher inspection entry or identity")
	}
	bound := DispatchWorkflowIntent{Intent: i.Intent, NativeRole: i.NativeRole}.BoundIntent()
	if err := bound.Validate(false); err != nil {
		return nil, err
	}
	original, derived, err := captureDispatchPackages(i.Intent)
	if err != nil {
		return nil, fmt.Errorf("dispatcher inspection package capture failed")
	}
	if !reflect.DeepEqual(original.Descriptor().Skills, derived.Descriptor().Skills) {
		return nil, fmt.Errorf("dispatcher inspection catalog bindings differ")
	}
	a, err := original.Binding(i.Entry)
	if err != nil {
		return nil, fmt.Errorf("dispatcher inspection entry is undeclared")
	}
	b, err := derived.Binding(i.Entry)
	if err != nil || !reflect.DeepEqual(a, b) {
		return nil, fmt.Errorf("dispatcher inspection target binding differs")
	}
	originalClosure, err := original.workflowClosureEntries(a.Workflow)
	if err != nil {
		return nil, fmt.Errorf("dispatcher inspection original target closure unavailable")
	}
	derivedClosure, err := derived.workflowClosureEntries(b.Workflow)
	if err != nil || !reflect.DeepEqual(originalClosure, derivedClosure) {
		return nil, fmt.Errorf("dispatcher inspection target dependency closure differs")
	}
	source := derived.admission(b)
	request, _, err := captureDispatchPlanSource(ctx, bound, source)
	if err != nil {
		return nil, fmt.Errorf("dispatcher inspection workspace capture failed")
	}
	report := clirunner.InspectPlan(ctx, request)
	plan, err := dispatchPurePlanProjection(bound, request, report)
	if err != nil {
		return nil, err
	}
	plan.Identity = ""
	plan.Kind = "dispatcher-entry-structural-plan-v1"
	plan.SelectionBinding = "captured-cross-entry-inspection-only"
	target := struct {
		Binding Skill
		Closure []PackageEntry
	}{b, originalClosure}
	p := &DispatchEntryPlanEvidence{Version: 1, Kind: "dispatcher-entry-plan-pure-v1", Status: "unsupported", CallerDigest: entryPlanDigest(i.Intent.Scope.Provenance()), CallerSkill: i.Intent.Scope.Skill, Entry: i.Entry, TargetDigest: entryPlanDigest(target), CatalogDigest: entryPlanDigest(derived.Descriptor().Skills), Plan: plan}
	if report.Pending && report.Bound {
		p.Status = "pending"
	} else if report.Admitted {
		p.Status = "structurally_admitted"
	}
	// Never turn classification/identity failures into a reusable proof. A valid
	// unsupported report can still bind exact prospective structural evidence.
	if report.ConfigDigest != "" && report.EngineIdentity == "verified_from_build_metadata" {
		p.Identity = entryPlanDigest(struct {
			Evidence       *DispatchEntryPlanEvidence
			Intent         DispatchIntent
			Role           string
			PlanID         string
			Build          map[string]string
			EngineIdentity string
		}{p, i.Intent, i.NativeRole, report.Identity, report.Build, report.EngineIdentity})
	}
	if i.ExpectedIdentity != "" && p.Identity != i.ExpectedIdentity {
		return nil, fmt.Errorf("dispatcher entry inspection identity differs")
	}
	return p, nil
}

func (b *dispatcherBridge) handleEntryPlanPure(ctx context.Context, call dispatcherCall) (json.RawMessage, error) {
	var i DispatchEntryPlanIntent
	if err := decodeDispatchPayload(call.Payload, &i); err != nil {
		return nil, err
	}
	if i.Intent.Scope != b.scope {
		return nil, fmt.Errorf("dispatcher entry inspection scope differs")
	}
	p, err := InspectDispatchEntryPlanPure(ctx, i)
	if err != nil {
		return nil, err
	}
	return json.Marshal(p)
}
