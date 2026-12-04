package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// DispatchComponentIntent selects captured source controls, never a runnable
// workflow. File hashes are independent expectations, not capability reports.
type DispatchComponentIntent struct {
	Intent                      DispatchIntent `json:"intent"`
	NativeRole                  string         `json:"native_role,omitempty"`
	Component                   string         `json:"component"`
	Job                         string         `json:"job"`
	Step                        int            `json:"step"`
	InputsClassification        string         `json:"inputs_classification"`
	Inputs                      map[string]any `json:"inputs"`
	OriginalComponentFileSHA256 string         `json:"original_component_file_sha256"`
	DerivedComponentFileSHA256  string         `json:"derived_component_file_sha256"`
	ExpectedIdentity            string         `json:"expected_identity,omitempty"`
}

type DispatchComponentProvenance struct {
	CallerDigest                string `json:"caller_digest"`
	OriginalPackageDigest       string `json:"original_package_digest"`
	DerivedPackageDigest        string `json:"derived_package_digest"`
	HostDigest                  string `json:"host_digest"`
	RequestDigest               string `json:"request_digest"`
	WorkspaceDigest             string `json:"workspace_digest"`
	Component                   string `json:"component"`
	Coordinate                  string `json:"coordinate"`
	OriginalComponentFileSHA256 string `json:"original_component_file_sha256"`
	DerivedComponentFileSHA256  string `json:"derived_component_file_sha256"`
	OriginalClosureDigest       string `json:"original_closure_digest"`
	DerivedClosureDigest        string `json:"derived_closure_digest"`
	CatalogDigest               string `json:"catalog_digest"`
	ConfigSHA256                string `json:"config_sha256,omitempty"`
	SourcesDigest               string `json:"sources_digest,omitempty"`
	InputsDigest                string `json:"inputs_digest,omitempty"`
}

// DispatchComponentEvidence has its own proof domain. Scoped evidence describes
// relevant controls only; applications still bind task semantics and successful
// prior work. No legacy plan identity or execution authority is returned.
type DispatchComponentEvidence struct {
	Version            int                                    `json:"version"`
	Kind               string                                 `json:"kind"`
	Identity           string                                 `json:"identity,omitempty"`
	Status             string                                 `json:"status"`
	Reason             string                                 `json:"reason,omitempty"`
	ExecutionAuthority string                                 `json:"execution_authority"`
	TaskPayload        string                                 `json:"task_payload"`
	Provenance         DispatchComponentProvenance            `json:"provenance"`
	DefinitionSHA256   string                                 `json:"definition_sha256,omitempty"`
	DefinitionDigest   string                                 `json:"definition_digest,omitempty"`
	OutputDigest       string                                 `json:"output_digest,omitempty"`
	SelectedRole       string                                 `json:"selected_role,omitempty"`
	SelectedRuntime    string                                 `json:"selected_runtime,omitempty"`
	EffectiveControls  *DispatchOccurrenceControls            `json:"effective_controls,omitempty"`
	Scoped             *clirunner.PlanOccurrenceReuseEvidence `json:"scoped,omitempty"`
}

func componentDigest(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(append([]byte("dispatcher-component-controls-v1\x00"), raw...))
	return hex.EncodeToString(sum[:])
}

var componentJobName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func (i *DispatchComponentIntent) UnmarshalJSON(raw []byte) error {
	type wire DispatchComponentIntent
	var value wire
	if err := decodeDispatchPayload(raw, &value); err != nil {
		return err
	}
	if err := workflowFields(raw, "intent", "native_role", "component", "job", "step", "inputs_classification", "inputs", "original_component_file_sha256", "derived_component_file_sha256", "expected_identity"); err != nil {
		return err
	}
	nested, _ := json.Marshal(map[string]any{"intent": json.RawMessage(rawIntent(raw))})
	var workflow DispatchWorkflowIntent
	if err := json.Unmarshal(nested, &workflow); err != nil {
		return err
	}
	*i = DispatchComponentIntent(value)
	return nil
}

func componentReachable(p *CapturedPackage, entry, selected string) bool {
	seen := map[string]bool{}
	var visit func(string) bool
	visit = func(ref string) bool {
		if seen[ref] {
			return false
		}
		seen[ref] = true
		if ref == selected {
			return p.workflowFiles[ref] != nil
		}
		for child := range p.workflowCalls[ref] {
			if visit(child) {
				return true
			}
		}
		return false
	}
	return visit(entry)
}

func componentFileSHA(p *CapturedPackage, ref string) string {
	for _, entry := range p.manifest.Entries {
		if entry.Path == ref && entry.Kind == "file" {
			return entry.SHA256
		}
	}
	return ""
}

// Component skill directories must already be in the selected captured package.
// Resolve reference spelling without opening any external path or credential.
func componentSkillSources(ctx context.Context, p *CapturedPackage, root, ref, jobName string, position int, classification string, inputs map[string]any) ([]workflows.NativePlanSkill, error) {
	raw, err := p.ReadFile(ref)
	if err != nil {
		return nil, err
	}
	w, err := workflows.Parse(raw)
	if err != nil {
		return nil, err
	}
	job, ok := w.Jobs[jobName]
	if !ok || position < 1 || position > len(job.Steps) {
		return nil, nil // The component inspector owns coordinate diagnostics.
	}
	value := job.Steps[position-1].With["skill"]
	if value == nil {
		return nil, nil
	}
	selection, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid_component_skill_selection")
	}
	name, ok := selection["input"].(string)
	if !ok || w.On.WorkflowCall == nil || w.On.WorkflowCall.Inputs[name].Type != "skill" {
		return nil, fmt.Errorf("invalid_component_skill_selection")
	}
	inputs, err = workflows.ResolveNativeComponentInputs(ctx, raw, classification, inputs)
	if err != nil {
		return nil, err
	}
	// Only the actual selected step's declared skill source is relevant. Other
	// defaults may belong to different tasks and grant no source-read authority.
	if inputs[name] == nil {
		return nil, nil
	}
	var source workflows.SkillReference
	encoded, _ := json.Marshal(inputs[name])
	if json.Unmarshal(encoded, &source) != nil || source.Directory == "" || source.Package != nil || !filepath.IsAbs(source.Directory) || filepath.Clean(source.Directory) != source.Directory {
		return nil, fmt.Errorf("invalid_component_skill_source")
	}
	prefix, err := filepath.Rel(root, source.Directory)
	prefix = filepath.ToSlash(prefix)
	if err != nil || prefix == "." || prefix == ".." || strings.HasPrefix(prefix, "../") || strings.Contains(prefix, "\\") {
		return nil, fmt.Errorf("foreign_component_skill_source")
	}
	f, ok := p.files[prefix]
	if !ok || !f.mode.IsDir() {
		return nil, fmt.Errorf("missing_component_skill_source")
	}
	return []workflows.NativePlanSkill{{Input: name, Prefix: prefix}}, nil
}

func InspectDispatchComponentControls(ctx context.Context, i DispatchComponentIntent) (*DispatchComponentEvidence, error) {
	// Library callers do not pass through JSON decoding. Own both input graphs
	// before Validate, hashing or skill-reference decoding can encode a value.
	var err error
	i.Inputs, err = workflows.OwnNativeComponentInputs(i.InputsClassification, i.Inputs)
	if err != nil {
		return nil, err
	}
	i.Intent.Inputs, err = workflows.OwnNativeComponentInputs(i.InputsClassification, i.Intent.Inputs)
	if err != nil {
		return nil, err
	}
	ref, err := workflows.CanonicalLocalRef(i.Component)
	if err != nil || ref != i.Component || !componentJobName.MatchString(i.Job) || i.Step < 1 || i.InputsClassification != "nonsecret" || !dispatchDigest(i.OriginalComponentFileSHA256) || !dispatchDigest(i.DerivedComponentFileSHA256) || i.ExpectedIdentity != "" && !dispatchDigest(i.ExpectedIdentity) {
		return nil, fmt.Errorf("invalid_component_inspection")
	}
	bound := DispatchWorkflowIntent{Intent: i.Intent, NativeRole: i.NativeRole}.BoundIntent()
	if err := bound.Validate(false); err != nil {
		return nil, err
	}
	original, derived, err := captureDispatchPackages(i.Intent)
	if err != nil {
		return nil, fmt.Errorf("component_package_capture_failed")
	}
	if !reflect.DeepEqual(original.Descriptor().Skills, derived.Descriptor().Skills) {
		return nil, fmt.Errorf("component_catalog_changed")
	}
	a, _ := original.Binding(i.Intent.Scope.Skill)
	b, _ := derived.Binding(i.Intent.Scope.Skill)
	if !componentReachable(original, a.Workflow, ref) || !componentReachable(derived, b.Workflow, ref) {
		return nil, fmt.Errorf("foreign_component")
	}
	if componentFileSHA(original, ref) != i.OriginalComponentFileSHA256 || componentFileSHA(derived, ref) != i.DerivedComponentFileSHA256 {
		return nil, fmt.Errorf("component_file_identity_changed")
	}
	originalClosure, err := original.workflowClosureEntries(ref)
	if err != nil {
		return nil, fmt.Errorf("component_closure_unavailable")
	}
	derivedClosure, err := derived.workflowClosureEntries(ref)
	if err != nil {
		return nil, fmt.Errorf("component_closure_unavailable")
	}
	request, _, err := captureDispatchPlanSource(ctx, bound, derived.admission(b))
	if err != nil {
		return nil, fmt.Errorf("component_workspace_capture_failed")
	}
	skills, err := componentSkillSources(ctx, derived, i.Intent.DerivedRoot, ref, i.Job, i.Step, i.InputsClassification, i.Inputs)
	if err != nil {
		return nil, err
	}
	selection := workflows.NativeComponentSelection{Workflow: ref, Job: i.Job, Step: i.Step, Classification: i.InputsClassification, Inputs: i.Inputs, Skills: skills}
	report := clirunner.InspectComponentControls(ctx, request, selection)
	p := &DispatchComponentEvidence{Version: 1, Kind: "dispatcher-component-controls-v1", Status: "unsupported", ExecutionAuthority: "none", TaskPayload: "not_validated", SelectedRole: report.SelectedRole, SelectedRuntime: report.SelectedRuntime}
	p.Provenance = DispatchComponentProvenance{CallerDigest: componentDigest(i.Intent.Scope.Provenance()), OriginalPackageDigest: i.Intent.Scope.OriginalDigest, DerivedPackageDigest: i.Intent.DerivedDigest, HostDigest: i.Intent.Scope.HostDigest, RequestDigest: i.Intent.Scope.RequestDigest, WorkspaceDigest: bound.Provenance().WorkspaceDigest, Component: ref, Coordinate: fmt.Sprintf("%s/jobs/%s/steps/%d", ref, i.Job, i.Step), OriginalComponentFileSHA256: i.OriginalComponentFileSHA256, DerivedComponentFileSHA256: i.DerivedComponentFileSHA256, OriginalClosureDigest: componentDigest(originalClosure), DerivedClosureDigest: componentDigest(derivedClosure), CatalogDigest: componentDigest(derived.Descriptor().Skills), ConfigSHA256: report.ConfigDigest}
	if report.ConfigDigest != "" {
		p.Provenance.SourcesDigest = componentDigest(report.Sources)
		p.Provenance.InputsDigest = componentDigest(i.Inputs)
	}
	if len(report.Occurrences) == 1 {
		o := report.Occurrences[0]
		p.Reason = o.Reason
		if o.Status == "pending" {
			p.Status = "pending"
		}
		if o.Reason == "component_inactive" {
			p.Status = "inactive"
		}
		if o.Status == "admitted" {
			p.DefinitionSHA256, p.DefinitionDigest, p.OutputDigest = o.DefinitionSHA256, o.DefinitionDigest, o.OutputDigest
			p.EffectiveControls = &DispatchOccurrenceControls{Model: o.Model, Effort: o.Effort, EffortProfile: o.EffortProfile, NativeTools: append([]string{}, o.NativeTools...), BrokerGrants: append([]workflows.ToolGrant{}, o.BrokerGrants...), Turns: o.Turns, TurnCeiling: o.TurnCeiling, FormattingTool: o.FormattingTool}
			if o.ReuseEvidence != nil && o.ReuseEvidence.Status == "admitted" {
				p.Status = "controls_admitted"
				p.Scoped = o.ReuseEvidence
			} else if o.ReuseEvidence != nil {
				p.Reason = o.ReuseEvidence.Reason
			}
		}
	} else if len(report.Diagnostics) > 0 {
		p.Reason = report.Diagnostics[0]
	}
	if report.ConfigDigest != "" && report.EngineIdentity == "verified_from_build_metadata" {
		p.Identity = componentDigest(struct {
			Evidence *DispatchComponentEvidence
			Intent   DispatchIntent
			Role     string
			Build    map[string]string
		}{p, i.Intent, i.NativeRole, report.Build})
	}
	if i.ExpectedIdentity != "" && p.Identity != i.ExpectedIdentity {
		return nil, fmt.Errorf("component_inspection_identity_changed")
	}
	return p, nil
}

func (b *dispatcherBridge) handleComponentControls(ctx context.Context, call dispatcherCall) (json.RawMessage, error) {
	var i DispatchComponentIntent
	if err := decodeDispatchPayload(call.Payload, &i); err != nil {
		return nil, err
	}
	if i.Intent.Scope != b.scope {
		return nil, fmt.Errorf("component_inspection_scope_changed")
	}
	p, err := InspectDispatchComponentControls(ctx, i)
	if err != nil {
		return nil, err
	}
	return json.Marshal(p)
}
