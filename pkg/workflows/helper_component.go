package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// HelperComponentSelection contains query data, never source or identity claims.
// Both read operations use this selection; skill sources cannot be supplied here.
type HelperComponentSelection struct {
	Workflow       string         `json:"workflow"`
	Job            string         `json:"job"`
	Step           int            `json:"step"`
	Classification string         `json:"inputs_classification"`
	Inputs         map[string]any `json:"inputs"`
}

// NativeOccurrenceReuseEvidence describes controls only. Applications bind the
// complete assignment, selected definition and successful prior work separately.
type NativeOccurrenceReuseEvidence struct {
	Version           int    `json:"version"`
	Status            string `json:"status"`
	Reason            string `json:"reason,omitempty"`
	Identity          string `json:"identity,omitempty"`
	RuntimeIdentity   string `json:"runtime_identity,omitempty"`
	WorkspaceIdentity string `json:"workspace_identity,omitempty"`
	SkillStatus       string `json:"skill_status"`
	SkillIdentity     string `json:"skill_identity,omitempty"`
}

type NativeComponentEffectiveControls struct {
	Model          string      `json:"model"`
	Effort         string      `json:"effort"`
	EffortProfile  string      `json:"effort_profile,omitempty"`
	NativeTools    []string    `json:"native_tools"`
	BrokerGrants   []ToolGrant `json:"broker_grants"`
	Turns          int         `json:"turns"`
	TurnCeiling    int         `json:"turn_ceiling"`
	FormattingTool bool        `json:"formatting_tool"`
}

// NativeSelectedSkillControls preserves the engine-owned selected projection.
// Argument and child text remain bound by digests and are never echoed.
type NativeSelectedSkillControls struct {
	Identity                     string   `json:"identity"`
	BindingRef                   string   `json:"binding_ref"`
	Profile                      string   `json:"profile"`
	ArgumentsDigest              string   `json:"arguments_digest"`
	ChildrenDigest               string   `json:"children_digest"`
	Resources                    []string `json:"resources"`
	EffectiveTools               []string `json:"effective_parent_tools"`
	ResolvedEffort               string   `json:"resolved_effort"`
	ContinuationRequiresEvidence bool     `json:"continuation_requires_evidence"`
}

// NativeComponentControls is produced only by the actual configured engine.
type NativeComponentControls struct {
	SelectedSkill     *NativeSelectedSkillControls      `json:"selected_skill,omitempty"`
	Status            string                            `json:"status"`
	Reason            string                            `json:"reason,omitempty"`
	DefinitionSHA256  string                            `json:"definition_sha256,omitempty"`
	DefinitionDigest  string                            `json:"definition_digest,omitempty"`
	OutputDigest      string                            `json:"output_digest,omitempty"`
	SelectedRole      string                            `json:"selected_role,omitempty"`
	SelectedRuntime   string                            `json:"selected_runtime,omitempty"`
	EffectiveControls *NativeComponentEffectiveControls `json:"effective_controls,omitempty"`
	Scoped            *NativeOccurrenceReuseEvidence    `json:"scoped,omitempty"`
}

// NativePlanComponentInspector extends the actual engine, not application input.
// The caller supplies owned retained sources and the engine verification record.
type NativePlanComponentInspector interface {
	InspectNativePlanComponentControls(context.Context, *NativePlanCapture, json.RawMessage, HelperComponentSelection) (*NativeComponentControls, error)
}

// NativePlanSelectedComponentInspector reads only selected sources already
// owned by the retained capture. Query data cannot supply a source mapping.
type NativePlanSelectedComponentInspector interface {
	InspectNativePlanSelectedComponentControls(context.Context, *NativePlanCapture, json.RawMessage, HelperComponentSelection) (*NativeComponentControls, error)
}

type HelperComponentEvidence struct {
	Version            int                      `json:"version"`
	Kind               string                   `json:"kind"`
	ExecutionAuthority string                   `json:"execution_authority"`
	TaskPayload        string                   `json:"task_payload"`
	CurrentRun         *HelperCurrentRun        `json:"current_run"`
	Coordinate         string                   `json:"coordinate"`
	ComponentSHA256    string                   `json:"component_file_sha256"`
	InputsDigest       string                   `json:"inputs_digest"`
	Controls           *NativeComponentControls `json:"controls"`
}

func decodeHelperComponent(raw []byte) (HelperComponentSelection, error) {
	var request struct {
		Operation string                   `json:"operation"`
		Component HelperComponentSelection `json:"component"`
	}
	var fields map[string]json.RawMessage
	var component map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &request) != nil || json.Unmarshal(raw, &fields) != nil ||
		len(fields) != 2 || fields["operation"] == nil || json.Unmarshal(fields["component"], &component) != nil || len(component) != 5 {
		return HelperComponentSelection{}, fmt.Errorf("invalid helper component request")
	}
	for _, key := range []string{"workflow", "job", "step", "inputs_classification", "inputs"} {
		if component[key] == nil {
			return HelperComponentSelection{}, fmt.Errorf("invalid helper component request")
		}
	}
	selected := request.Component
	ref, err := CanonicalLocalRef(selected.Workflow)
	if err != nil || ref != selected.Workflow || !idPattern.MatchString(selected.Job) || selected.Step < 1 || selected.Classification != "nonsecret" || selected.Inputs == nil {
		return HelperComponentSelection{}, fmt.Errorf("invalid helper component selection")
	}
	selected.Inputs, err = OwnNativeComponentInputs(selected.Classification, selected.Inputs)
	return selected, err
}

func (s *taskStateService) inspectHelperComponent(ctx context.Context, invocation *helperInvocation, selected HelperComponentSelection) (*HelperComponentEvidence, error) {
	return s.inspectHelperComponentMode(ctx, invocation, selected, false)
}
func (s *taskStateService) inspectHelperSelectedComponent(ctx context.Context, invocation *helperInvocation, selected HelperComponentSelection) (*HelperComponentEvidence, error) {
	return s.inspectHelperComponentMode(ctx, invocation, selected, true)
}
func (s *taskStateService) inspectHelperComponentMode(ctx context.Context, invocation *helperInvocation, selected HelperComponentSelection, selectedSkills bool) (*HelperComponentEvidence, error) {
	current, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if s.executor == nil {
		return nil, fmt.Errorf("actual component inspector unavailable")
	}
	var inspect func(context.Context, *NativePlanCapture, json.RawMessage, HelperComponentSelection) (*NativeComponentControls, error)
	if selectedSkills {
		inspector, ok := s.executor.Agents.(NativePlanSelectedComponentInspector)
		if !ok {
			return nil, fmt.Errorf("actual selected component inspector unavailable")
		}
		inspect = inspector.InspectNativePlanSelectedComponentControls
	} else {
		inspector, ok := s.executor.Agents.(NativePlanComponentInspector)
		if !ok {
			return nil, fmt.Errorf("actual component inspector unavailable")
		}
		inspect = inspector.InspectNativePlanComponentControls
	}
	// Consume the actual capture from this request's installed/current family
	// verification. Restoring it again would add source reads without authority.
	view := &verifiedNativePlanRead{id: current.OriginalAction.RunID}
	_, _, bound, err := s.executor.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, err
	}
	if view.run == nil || view.run.ID != view.id || view.run.OriginID != current.RootRunID || view.run.NativePlanSHA != current.NativePlanIdentity || bound == nil || bound.ExpectedIdentity != current.NativePlanIdentity {
		return nil, fmt.Errorf("component verified original binding differs")
	}
	if err = s.executor.checkCapturedNativePlanEnvelope(bound.Capture); err != nil {
		return nil, err
	}
	controls, err := inspect(ctx, bound.Capture, bound.Engine, selected)
	if err != nil {
		return nil, err
	}
	// Inspection is not a lease. Recheck retained admission and current ownership
	// after the actual engine has finished reading its captured component.
	after, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *after != *current || controls == nil {
		return nil, fmt.Errorf("helper component ownership changed")
	}
	file, ok := bound.Capture.files[selected.Workflow]
	if !ok {
		return nil, fmt.Errorf("foreign_component")
	}
	source := sha256.Sum256(file)
	inputs, err := json.Marshal(selected.Inputs)
	if err != nil {
		return nil, err
	}
	kind := "helper-component-controls-v1"
	if selectedSkills {
		kind = "helper-selected-component-controls-v1"
	}
	inputSHA := sha256.Sum256(append([]byte(kind+"\x00"), inputs...))
	return &HelperComponentEvidence{Version: 1, Kind: kind, ExecutionAuthority: "none", TaskPayload: "not_validated", CurrentRun: current,
		Coordinate:      fmt.Sprintf("%s/jobs/%s/steps/%d", selected.Workflow, selected.Job, selected.Step),
		ComponentSHA256: hex.EncodeToString(source[:]), InputsDigest: hex.EncodeToString(inputSHA[:]), Controls: controls}, nil
}
