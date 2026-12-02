package workflows

import (
	"context"
	"encoding/json"
	"path/filepath"
)

// NativePlanStructuralControls are the actual configured engine's pure control
// checks. They must not discover credentials, pin runtimes or perform preflight.
// Supplying callbacks confers no authority to execute or restore a workflow.
type NativePlanStructuralControls struct {
	Occurrence func(AgentRequest) (AgentRequest, error)
	Task       func(*AgentDefinition) (*AgentDefinition, error)
	Output     func(*AgentOutputContract) error
	Skill      func(*SkillInvocation) (*SkillInvocation, error)
}

// VerifySnapshot compares only source-derived workflow definitions/hashes,
// supplied inputs, entry skill identities and static reusable ancestry. It is a
// partial error-only structural check, not an execution admission assertion.
// The actual engine must separately verify its build/policy, roles, execution,
// orchestration/effect fields and retained ownership before any activation.
// The complete engine verifier consumes this as one comparison, never authority.
// NativePlanSnapshotVerifier is request-local comparison state. It retains one
// source projection, not a full parsed definition closure for every descendant.
// Creating it grants no execution authority and performs no runtime discovery.
type NativePlanSnapshotVerifier struct {
	plan        *NativePlan
	origin      string
	expected    Snapshot
	bound       bool
	definitions any
}

func (c *NativePlanCapture) PrepareSnapshotVerification(ctx context.Context, entry, origin string, bound bool, controls NativePlanStructuralControls) (*NativePlanSnapshotVerifier, error) {
	if c == nil || len(origin) != 32 || !hexID(origin) {
		return nil, nativePlanInvalid()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	plan, inputs, err := c.executionInspection(ctx, entry)
	if err != nil {
		return nil, nativePlanVerificationError(err)
	}
	all, sources, err := c.executionProjectionWithInputs(ctx, entry, origin, controls, inputs)
	if err != nil {
		return nil, err
	}
	req := RunRequest{skillInputs: SkillInputIdentities(sources)}
	if bound {
		req.nativePlanBinding = &NativePlanBinding{}
	}
	expected, err := snapshotFor(all, req, nil, 0)
	if err != nil {
		return nil, err
	}
	var definitions any = all
	if bound {
		definitions, err = compactNativeDefinitions(ctx, all)
		if err != nil {
			return nil, err
		}
	}
	// Tasks contain per-occurrence mutable output controls. Their validation has
	// completed; ancestry needs only the small call coordinate/input table.
	plan.Tasks = nil
	expected.Definitions = nil
	return &NativePlanSnapshotVerifier{plan: plan, origin: origin, expected: expected, bound: bound, definitions: definitions}, nil
}
func (v *NativePlanSnapshotVerifier) Verify(ctx context.Context, run Run, snap Snapshot) error {
	if v == nil || nativeString(snap.Metadata, "origin_run_id") != v.origin || (snap.NativePlan != nil) != v.bound {
		return nativePlanInvalid()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ids := make([]string, len(v.plan.calls))
	var occurrence *nativePlanInvocation
	for i := range v.plan.calls {
		call := &v.plan.calls[i]
		ids[i] = v.origin
		if call.parent >= 0 {
			ids[i] = reusableChildID(ids[call.parent], call.job, initialJobIteration)
		}
		if ids[i] != run.ID {
			continue
		}
		if occurrence != nil || call.ref != run.WorkflowRef {
			return nativePlanInvalid()
		}
		if call.parent < 0 {
			if snap.ReusableInvocation != nil {
				return nativePlanInvalid()
			}
		} else if edge := snap.ReusableInvocation; edge == nil || edge.ParentRunID != ids[call.parent] || edge.JobID != call.job || edge.Iteration != initialJobIteration {
			return nativePlanInvalid()
		}
		occurrence = call
	}
	if occurrence == nil {
		return nativePlanInvalid()
	}
	var actual any = snap.Definitions
	if v.bound {
		var err error
		actual, err = compactNativeDefinitions(ctx, snap.Definitions)
		if err != nil {
			return err
		}
	}
	expectedSkills := map[string]string(nil)
	if occurrence.parent < 0 {
		expectedSkills = v.expected.SkillInputs
	}
	project := func(defs any, hashes map[string]string, inputs map[string]any, skills map[string]string) any {
		return struct {
			Definitions any               `json:"definitions"`
			Hashes      map[string]string `json:"hashes"`
			Inputs      map[string]any    `json:"inputs,omitempty"`
			Skills      map[string]string `json:"skill_inputs,omitempty"`
		}{defs, hashes, inputs, skills}
	}
	a, err := json.Marshal(project(v.definitions, v.expected.Hashes, occurrence.inputs, expectedSkills))
	if err != nil {
		return nativePlanInvalid()
	}
	b, err := json.Marshal(project(actual, snap.Hashes, snap.Inputs, snap.SkillInputs))
	if err != nil || string(a) != string(b) {
		return nativePlanInvalid()
	}
	return nil
}
func (c *NativePlanCapture) VerifySnapshot(ctx context.Context, entry string, run Run, snap Snapshot, controls NativePlanStructuralControls) error {
	verifier, err := c.PrepareSnapshotVerification(ctx, entry, nativeString(snap.Metadata, "origin_run_id"), snap.NativePlan != nil, controls)
	if err != nil {
		return err
	}
	return verifier.Verify(ctx, run, snap)
}

// executionInspection is the shared bounded source walk for fresh projection
// and snapshot comparison. A partial occurrence cannot authorize projection.
func (c *NativePlanCapture) executionInspection(ctx context.Context, entry string) (*NativePlan, map[string]any, error) {
	plan, inputs, err := c.inspectWithInputs(ctx, entry, newNativePlanMaterialization(ctx))
	if err != nil {
		return nil, nil, err
	}
	for _, task := range plan.Tasks {
		if task.Reason != "" && !(c.selection.Envelope != nil && task.Pending) {
			return nil, nil, nativePlanInvalid()
		}
	}
	return plan, inputs, nil
}

// executionProjection is shared by exact snapshot verification and fresh bound
// execution. It derives only from the immutable capture and pure engine controls.
func (c *NativePlanCapture) executionProjection(ctx context.Context, entry, origin string, controls NativePlanStructuralControls) (map[string]*Workflow, map[string]*SkillSource, error) {
	_, inputs, err := c.executionInspection(ctx, entry)
	if err != nil {
		return nil, nil, err
	}
	return c.executionProjectionWithInputs(ctx, entry, origin, controls, inputs)
}

func (c *NativePlanCapture) executionProjectionWithInputs(ctx context.Context, entry, origin string, controls NativePlanStructuralControls, inputs map[string]any) (map[string]*Workflow, map[string]*SkillSource, error) {
	if c == nil || controls.Task == nil || controls.Output == nil || controls.Skill == nil {
		return nil, nil, nativePlanInvalid()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	all, err := (&Executor{}).loadCaptured(ctx, c, entry, controls.Task, controls.Output)
	if err != nil {
		return nil, nil, nativePlanVerificationError(err)
	}
	if nativePlanCredentialMaterial(inputs) {
		return nil, nil, nativePlanInvalid()
	}
	sources, err := capturedOwnedPlanSkills(ctx, all[entry], inputs, c.sources, c.selection)
	if err != nil {
		return nil, nil, nativePlanVerificationError(err)
	}
	projections := newNativePlanSkillProjections()
	bindings := &NativePlanSkillBindings{}
	text, err := newNativePlanSkillText(ctx).newContext(inputs)
	if err != nil {
		return nil, nil, err
	}
	err = admitSkillSteps(all, entry, sources, inputs, func() bool { return true }, func(source *SkillSource, selection *SkillSelection, _ bool) (*SkillBinding, error) {
		binding, err := projections.binding(ctx, source, selection)
		if err != nil {
			return nil, err
		}
		binding.Assets.OriginID = origin
		id := bindings.Add(*binding)
		return bindings.reference(id)
	}, func(step Step, w *Workflow, binding *SkillBinding, selection *SkillSelection, inputs map[string]any) (Step, error) {
		// An explicit absolute workspace prevents filepath.Abs from reading CWD.
		workspace := c.selection.Workspace
		if !filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace {
			return step, nativePlanInvalid()
		}
		ec := expressionContext{Inputs: inputs, skillText: text}
		plan, err := buildSkillInvocation(step, w, binding, selection, ec, func() (string, error) {
			declared, err := skillInvocationWorkspaceText(step, ec)
			if err != nil {
				return "", err
			}
			return text.workspace(workspace, declared)
		})
		if err != nil {
			return step, err
		}
		assets := actionHash(binding.Assets)
		plan, err = controls.Skill(plan)
		if err != nil {
			return step, nativePlanVerificationError(err)
		}
		if plan == nil || actionHash(plan.Binding.Assets) != assets {
			return step, nativePlanInvalid()
		}
		plan.ID = skillPlanID(plan)
		step.With["workspace"], step.With["model"], step.Skill = plan.Workspace, plan.Model, plan
		return step, nil
	})
	if err != nil {
		return nil, nil, nativePlanVerificationError(err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return all, sources, nil
}

// ValidateStructuralControls checks all captured definition/catalog/output/skill
// controls with the actual engine's pure admission rules, including those behind
// pending branches. It does not admit a runtime occurrence or create state.
func (c *NativePlanCapture) ValidateStructuralControls(ctx context.Context, entry string, controls NativePlanStructuralControls) error {
	_, _, err := c.executionProjection(ctx, entry, "00000000000000000000000000000000", controls)
	return err
}
