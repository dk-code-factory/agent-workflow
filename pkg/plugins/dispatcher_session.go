package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

// DispatchSessionIntent extends a package intent with a subsidiary correlation
// and one purpose-specific native result coordinate. ExpectedIdentity is the
// actual inspect_plan result; it is compared by the controller before admission.
type DispatchSessionIntent struct {
	CaptureIdentity string `json:"capture_identity,omitempty"`
	// NativeRole names an existing workspace role, independently of definition selection.
	NativeRole       string         `json:"native_role,omitempty"`
	Intent           DispatchIntent `json:"intent"`
	CorrelationKey   string         `json:"correlation_key"`
	Purpose          string         `json:"purpose"`
	ResultWorkflow   string         `json:"result_workflow"`
	ResultJob        string         `json:"result_job"`
	ResultStep       string         `json:"result_step"`
	ExpectedIdentity string         `json:"expected_identity,omitempty"`
	// ExpectedPureIdentity is optional structural evidence from
	// inspect_plan_pure_v1. It never substitutes for ExpectedIdentity.
	ExpectedPureIdentity string `json:"expected_pure_identity,omitempty"`
}

func (i DispatchSessionIntent) Provenance() workflows.DispatchProvenance {
	p := i.Intent.Scope.Provenance()
	p.CorrelationKey = i.CorrelationKey
	if i.CorrelationKey != "" {
		p.AdmissionID = workflows.DispatchSessionRequestID(p.RequestID, i.CorrelationKey)
	}
	p.Purpose = i.Purpose
	p.NativeRole = i.NativeRole
	p.ResultWorkflow = i.ResultWorkflow
	p.ResultJob = i.ResultJob
	p.ResultStep = i.ResultStep
	return p
}

func (i DispatchSessionIntent) Validate(requireIdentity bool) error {
	if i.CaptureIdentity != "" && (i.Purpose != "workflow" || i.Intent.Scope.Skill != "dk-pr-iter" || !dispatchDigest(i.CaptureIdentity)) {
		return fmt.Errorf("invalid enclosing capture join")
	}
	if err := i.Intent.Validate(); err != nil {
		return err
	}
	if i.Intent.TaskGroup != "" {
		return fmt.Errorf("dispatcher bound sessions do not support task-group overrides")
	}
	if err := i.Provenance().Validate(i.Intent.Scope.Skill); err != nil {
		return err
	}
	if (i.CorrelationKey == "" && i.Purpose != "workflow") || requireIdentity && !dispatchDigest(i.ExpectedIdentity) || i.ExpectedIdentity != "" && !dispatchDigest(i.ExpectedIdentity) {
		return fmt.Errorf("dispatcher session requires correlation and exact plan identity")
	}
	if i.Purpose == "workflow" && requireIdentity && !dispatchDigest(i.ExpectedPureIdentity) {
		return fmt.Errorf("enclosing workflow requires exact pure plan identity")
	}
	if i.ExpectedPureIdentity != "" && !dispatchDigest(i.ExpectedPureIdentity) {
		return fmt.Errorf("dispatcher session requires exact pure plan identity")
	}
	return nil
}

// DispatchPlanEvidence excludes roles' configuration, credential references,
// filesystem paths, prompts and input values. Each occurrence is evidence about
// the selected captured plan, never a generic provider capability boolean.
type DispatchPlanEvidence struct {
	Boundaries         []workflows.NativePlanBoundary `json:"boundaries,omitempty"`
	SelectionBinding   string                         `json:"selection_binding"`
	ExecutionAuthority string                         `json:"execution_authority"`
	LocalRuntime       string                         `json:"local_runtime"`
	LiveConformance    string                         `json:"live_conformance"`
	Version            int                            `json:"version"`
	Identity           string                         `json:"identity,omitempty"`
	Bound              bool                           `json:"bound"`
	Pending            bool                           `json:"pending"`
	Admitted           bool                           `json:"admitted"`
	SelectedRole       string                         `json:"selected_role"`
	SelectedRuntime    string                         `json:"selected_runtime"`
	PolicyRevision     string                         `json:"policy_revision"`
	Diagnostics        []string                       `json:"diagnostics,omitempty"`
	Occurrences        []DispatchOccurrenceEvidence   `json:"occurrences,omitempty"`
}
type DispatchOccurrenceEvidence struct {
	Reason            string                      `json:"reason,omitempty"`
	DefinitionSHA256  string                      `json:"definition_sha256,omitempty"`
	DefinitionDigest  string                      `json:"definition_digest,omitempty"`
	ControlsDigest    string                      `json:"controls_digest,omitempty"`
	EffectiveControls *DispatchOccurrenceControls `json:"effective_controls,omitempty"`
	Coordinate        string                      `json:"coordinate"`
	Status            string                      `json:"status"`
	RoleIdentity      string                      `json:"role_identity"`
	RuntimePolicy     *workflows.NativeTaskPolicy `json:"runtime_policy,omitempty"`
	OutputDigest      string                      `json:"output_digest,omitempty"`
}

func DispatchPlanProjection(report clirunner.PlanAdmissionReport) DispatchPlanEvidence {
	p := DispatchPlanEvidence{Boundaries: report.Boundaries, SelectionBinding: report.SelectionBinding, ExecutionAuthority: report.ExecutionAuthority, LocalRuntime: report.LocalRuntime, LiveConformance: report.LiveConformance, Version: 1, Identity: report.Identity, Bound: report.Bound, Pending: report.Pending, Admitted: report.Admitted, SelectedRole: report.SelectedRole, SelectedRuntime: report.SelectedRuntime, PolicyRevision: report.PolicyRevision, Diagnostics: report.Diagnostics}
	for _, o := range report.Occurrences {
		p.Occurrences = append(p.Occurrences, DispatchOccurrenceEvidence{Coordinate: o.Coordinate, Status: o.Status, RoleIdentity: o.RoleIdentity, RuntimePolicy: o.NativePolicy, OutputDigest: o.OutputDigest})
	}
	return p
}

// CaptureDispatchPlan independently recaptures the exact installed entry and its
// package closure plus the workspace's agents.yml and declared instruction
// files. Neither sources nor capability reports are accepted from developer
// Python. The configured engine still compares its actual role configuration.
func CaptureDispatchPlan(ctx context.Context, i DispatchSessionIntent) (clirunner.PlanAdmissionRequest, *workflows.PackageSource, error) {
	var request clirunner.PlanAdmissionRequest
	if err := i.Validate(false); err != nil {
		return request, nil, err
	}
	source, err := CaptureDispatchAdmission(i.Intent)
	if err != nil {
		return request, nil, err
	}
	p := i.Provenance()
	source.Binding.Dispatch = &p
	return captureDispatchPlanSource(ctx, i, source)
}

// captureDispatchPlanSource captures workspace assets identically for all cold APIs.
func captureDispatchPlanSource(ctx context.Context, i DispatchSessionIntent, source *workflows.PackageSource) (clirunner.PlanAdmissionRequest, *workflows.PackageSource, error) {
	var request clirunner.PlanAdmissionRequest
	p := i.Provenance()
	request = clirunner.PlanAdmissionRequest{SchemaVersion: 1, NativeRole: i.NativeRole, Config: "agents.yml", WorkspaceClassification: "nonsecret", Workspace: i.Intent.Scope.Workspace, Workflow: source.Binding.Workflow, InputsClassification: "nonsecret", Inputs: i.Intent.Inputs}
	paths := make([]string, 0, len(source.Entries))
	seen := map[string]bool{}
	for _, entry := range source.Entries {
		paths = append(paths, entry.Path)
		seen[entry.Path] = true
		request.Sources = append(request.Sources, clirunner.PlanSource{Classification: "nonsecret", Input: entry})
	}
	c := newCollector(i.Intent.Scope.Workspace)
	config, err := c.read(request.Config)
	if err != nil {
		return request, nil, err
	}
	var cfg clirunner.Config
	if err = yaml.Unmarshal(config, &cfg); err != nil {
		return request, nil, fmt.Errorf("invalid workspace dispatcher configuration")
	}
	for _, role := range cfg.Agents {
		refs := append([]string{}, role.Instructions...)
		if role.Bridge != "" {
			refs = append(refs, role.Bridge)
		}
		for _, ref := range refs {
			name, err := localPath(ref)
			if err != nil || name != ref {
				return request, nil, fmt.Errorf("dispatcher configuration assets require canonical workspace-relative paths")
			}
			if _, err = c.read(path.Join(path.Dir(request.Config), name)); err != nil {
				return request, nil, err
			}
		}
		if role.Provider == "claude-sdk" && role.Bridge != "" {
			metadata := path.Join(path.Dir(role.Bridge), "node_modules/@anthropic-ai/claude-agent-sdk/package.json")
			if _, err = c.read(metadata); err != nil && !os.IsNotExist(err) {
				return request, nil, err
			}
		}
	}

	names := make([]string, 0, len(c.files))
	for name := range c.files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if seen[name] {
			return request, nil, fmt.Errorf("workspace configuration overlaps package source %s", name)
		}
		f := c.files[name]
		request.Sources = append(request.Sources, clirunner.PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: name, Mode: f.mode, Data: f.data}})
	}
	sort.Strings(paths)
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1, Package: &workflows.NativePlanPackage{Binding: source.Binding, Paths: paths}, RequestID: p.AdmissionRequestID(), SecretRefs: i.Intent.SecretRefs}
	if ctx.Err() != nil {
		return request, nil, ctx.Err()
	}
	request.Skills, err = capturedWorkflowSkillSources(ctx, source, i.Intent.DerivedRoot, request.Workflow, request.InputsClassification, request.Inputs)
	if err != nil {
		return request, nil, err
	}
	// Result reads never accept arbitrary coordinates outside this captured graph.
	// Inspection/admission validates the workflow closure; matching native tasks
	// are checked again when the durable result is read.
	raw, _ := json.Marshal(request)
	if len(raw) > 16<<20 {
		return request, nil, fmt.Errorf("dispatcher plan exceeds capture limit")
	}
	return request, source, nil
}

// Discover only declared entry skill inputs whose directories are already in
// this captured package. The full evaluator still owns input diagnostics and
// selected versus unused paths; an uncaptured reference can never bind a task.
func capturedWorkflowSkillSources(ctx context.Context, source *workflows.PackageSource, root, ref, classification string, inputs map[string]any) ([]workflows.NativePlanSkill, error) {
	var raw []byte
	for _, entry := range source.Entries {
		if entry.Path == ref {
			raw = entry.Data
			break
		}
	}
	w, err := workflows.Parse(raw)
	if err != nil || w.On.WorkflowCall == nil {
		return nil, nil
	}
	var names []string
	for name, input := range w.On.WorkflowCall.Inputs {
		if input.Type == "skill" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	resolved, err := workflows.ResolveNativeComponentInputs(ctx, raw, classification, inputs)
	if err != nil {
		return nil, ctx.Err() // Preserve the full evaluator's original diagnostics.
	}
	sort.Strings(names)
	var out []workflows.NativePlanSkill
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var selected workflows.SkillReference
		encoded, err := json.Marshal(resolved[name])
		if err != nil || json.Unmarshal(encoded, &selected) != nil || selected.Directory == "" || selected.Package != nil || !filepath.IsAbs(selected.Directory) || filepath.Clean(selected.Directory) != selected.Directory {
			continue
		}
		prefix, err := filepath.Rel(root, selected.Directory)
		prefix = filepath.ToSlash(prefix)
		if err != nil || prefix == "." || prefix == ".." || strings.HasPrefix(prefix, "../") || strings.Contains(prefix, "\\") {
			continue
		}
		found, valid := false, true
		for _, entry := range source.Entries {
			if entry.Path == prefix+"/SKILL.md" {
				_, err := workflows.ParseSkillMetadata(entry.Data)
				found = err == nil
			} else if strings.HasPrefix(entry.Path, prefix+"/") && path.Base(entry.Path) == "SKILL.md" {
				valid = false
			}
		}
		if found && valid {
			out = append(out, workflows.NativePlanSkill{Input: name, Prefix: prefix})
		}
	}
	return out, nil
}

type DispatchSessionRead struct {
	Session DispatchSessionIntent `json:"session"`
	RunID   string                `json:"run_id"`
}

func (b *dispatcherBridge) retainedSession(p *workflows.DispatchProjection, i DispatchSessionIntent) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Provenance != i.Provenance() || p.Package.Digest != i.Intent.DerivedDigest || p.Package.HostDigest != b.scope.HostDigest {
		return fmt.Errorf("retained dispatcher session identity differs")
	}
	return nil
}

func (b *dispatcherBridge) handleSession(ctx context.Context, call dispatcherCall) (json.RawMessage, error) {
	return b.handleBound(ctx, call, false)
}

func (b *dispatcherBridge) handleBound(ctx context.Context, call dispatcherCall, enclosing bool) (json.RawMessage, error) {
	return b.handleBoundKind(ctx, call, map[bool]string{true: "workflow", false: "session"}[enclosing])
}

func (b *dispatcherBridge) handleBoundKind(ctx context.Context, call dispatcherCall, kind string) (json.RawMessage, error) {
	enclosing := kind == "workflow"
	var i DispatchSessionIntent
	var read DispatchSessionRead
	if call.Operation == "identity_capture_result" || call.Operation == "session_result" || call.Operation == "read_gates" || call.Operation == "workflow_status" || call.Operation == "wait_workflow_status" || call.Operation == "read_workflow_result" {
		if err := decodeDispatchPayload(call.Payload, &read); err != nil {
			return nil, err
		}
		i = read.Session
		if len(read.RunID) != 32 || strings.Trim(read.RunID, "0123456789abcdef") != "" {
			return nil, fmt.Errorf("invalid dispatcher session run")
		}
	} else if err := decodeDispatchPayload(call.Payload, &i); err != nil {
		return nil, err
	}
	if (kind == "iter-identity" && i.Purpose != "iter-identity") || (kind != "iter-identity" && i.Purpose == "iter-identity") || (i.Purpose == "workflow") != enclosing {
		return nil, fmt.Errorf("dispatcher enclosing and subsidiary operations differ")
	}
	pure := call.Operation == "inspect_plan_pure_v1" || call.Operation == "inspect_plan_reuse_v1"
	if enclosing && !pure && !dispatchDigest(i.ExpectedPureIdentity) {
		return nil, fmt.Errorf("enclosing workflow requires exact pure plan identity")
	}
	if i.Intent.Scope != b.scope {
		return nil, fmt.Errorf("dispatcher session scope differs")
	}
	if err := i.Validate(call.Operation != "inspect_plan" && !pure); err != nil {
		return nil, err
	}
	var result any
	switch call.Operation {
	case "inspect_plan_reuse_v1":
		evidence, err := InspectDispatchPlanReuse(ctx, i)
		if err != nil {
			return nil, err
		}
		result = evidence
	case "inspect_plan_pure_v1":
		// Engine-owned capture and evaluation, deliberately independent of
		// callbacks which may ensure/recover the configured controller.
		evidence, err := InspectDispatchPlanPure(ctx, i)
		if err != nil {
			return nil, err
		}
		result = evidence
	case "inspect_plan":
		if b.ops.InspectPlan == nil {
			return nil, fmt.Errorf("dispatcher plan inspection unavailable")
		}
		if _, err := CaptureDispatchAdmission(i.Intent); err != nil {
			return nil, err
		}
		evidence, err := b.ops.InspectPlan(ctx, i)
		if err != nil {
			return nil, err
		}
		if evidence == nil || evidence.Version != 1 || evidence.Bound && !dispatchDigest(evidence.Identity) {
			return nil, fmt.Errorf("invalid controller plan evidence")
		}
		result = evidence
	case "lookup_session":
		if b.ops.LookupSession == nil {
			return nil, fmt.Errorf("dispatcher session lookup unavailable")
		}
		p, err := b.ops.LookupSession(ctx, i)
		if errors.Is(err, sql.ErrNoRows) {
			p, err = nil, nil
		}
		if err != nil {
			return nil, err
		}
		if p != nil {
			if err = b.retainedSession(p, i); err != nil {
				return nil, err
			}
		}
		result = struct {
			Found    bool                          `json:"found"`
			Retained *workflows.DispatchProjection `json:"retained,omitempty"`
		}{p != nil, p}
	case "start_session":
		if b.ops.StartSession == nil {
			return nil, fmt.Errorf("dispatcher bound session start unavailable")
		}
		key := i.Provenance().AdmissionRequestID()
		b.mu.Lock()
		attempted := b.sessions[key]
		b.mu.Unlock()
		if attempted {
			// Another invocation of the key is reconciliation-only. A found
			// authoritative outcome can return the original run; absence never
			// grants another call to StartSession.
			if b.ops.LookupSession != nil {
				p, err := b.ops.LookupSession(ctx, i)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, errors.Join(errDispatchUncertain, err)
				}
				if err == nil && p != nil {
					if err = b.retainedSession(p, i); err != nil {
						return nil, errors.Join(errDispatchUncertain, err)
					}
					return json.Marshal(p)
				}
			}
			return nil, errDispatchUncertain
		}
		if _, err := CaptureDispatchAdmission(i.Intent); err != nil {
			return nil, err
		}
		b.mu.Lock()
		if b.sessions[key] {
			b.mu.Unlock()
			return nil, errDispatchUncertain
		}
		b.sessions[key] = true
		b.mu.Unlock()
		p, err := b.ops.StartSession(ctx, i)
		if err != nil {
			return nil, errors.Join(errDispatchUncertain, err)
		}
		if err = b.retainedSession(p, i); err != nil {
			return nil, errors.Join(errDispatchUncertain, err)
		}
		result = p
	case "workflow_status", "wait_workflow_status":
		readStatus := b.ops.WorkflowStatus
		if call.Operation == "wait_workflow_status" {
			readStatus = b.ops.WaitWorkflowStatus
		}
		if readStatus == nil {
			return nil, fmt.Errorf("dispatcher workflow status unavailable")
		}
		r, err := readStatus(ctx, read)
		if err != nil {
			return nil, err
		}
		if r == nil || r.Version != 1 || r.PlanIdentity != i.ExpectedIdentity || r.Workflow == nil || r.Workflow.RunID != read.RunID {
			return nil, fmt.Errorf("dispatcher workflow status binding differs")
		}
		if err = b.retainedSession(r.Workflow, i); err != nil {
			return nil, err
		}
		if err = r.Validate(); err != nil {
			return nil, err
		}
		result = r
	case "read_workflow_result":
		if b.ops.WorkflowResult == nil {
			return nil, fmt.Errorf("dispatcher workflow result unavailable")
		}
		r, err := b.ops.WorkflowResult(ctx, read)
		if err != nil {
			return nil, err
		}
		if r == nil || r.Version != 1 || r.PlanIdentity != i.ExpectedIdentity || r.Workflow == nil || r.Workflow.RunID != read.RunID {
			return nil, fmt.Errorf("dispatcher workflow result binding differs")
		}
		if err = b.retainedSession(r.Workflow, i); err != nil {
			return nil, err
		}
		if err = r.Validate(); err != nil {
			return nil, err
		}
		result = r
	case "identity_capture_result":
		if b.ops.IdentityCaptureResult == nil {
			return nil, fmt.Errorf("identity capture result unavailable")
		}
		r, err := b.ops.IdentityCaptureResult(ctx, read)
		if err != nil {
			return nil, err
		}
		if r == nil || r.PlanIdentity != i.ExpectedIdentity || r.Capture == nil || r.Capture.RunID != read.RunID {
			return nil, fmt.Errorf("identity capture result binding differs")
		}
		if err = b.retainedSession(r.Capture, i); err != nil {
			return nil, err
		}
		if err = r.Validate(); err != nil {
			return nil, err
		}
		if err = b.retainIdentityClip(ctx, r); err != nil {
			return nil, err
		}
		result = r
	case "session_result":
		if b.ops.SessionResult == nil {
			return nil, fmt.Errorf("dispatcher session result unavailable")
		}
		r, err := b.ops.SessionResult(ctx, read)
		if err != nil {
			return nil, err
		}
		if r == nil || r.Version != 1 || r.PlanIdentity != i.ExpectedIdentity {
			return nil, fmt.Errorf("dispatcher result plan differs")
		}
		if err = b.retainedSession(r.Session, i); err != nil {
			return nil, err
		}
		if r.Session.RunID != read.RunID {
			return nil, fmt.Errorf("dispatcher result run differs")
		}
		result = r
	case "read_gates":
		if b.ops.ReadGates == nil {
			return nil, fmt.Errorf("dispatcher gate reads unavailable")
		}
		r, err := b.ops.ReadGates(ctx, read)
		if err != nil {
			return nil, err
		}
		if r == nil || r.Version != 1 || r.PlanIdentity != i.ExpectedIdentity {
			return nil, fmt.Errorf("dispatcher gate plan differs")
		}
		if err = b.retainedSession(r.Session, i); err != nil {
			return nil, err
		}
		if r.Session.RunID != read.RunID {
			return nil, fmt.Errorf("dispatcher gate run differs")
		}
		for _, g := range r.Gates {
			if g.OriginID != read.RunID {
				return nil, fmt.Errorf("dispatcher gate origin differs")
			}
		}
		result = r
	default:
		return nil, fmt.Errorf("unsupported dispatcher session operation")
	}
	return json.Marshal(result)
}
