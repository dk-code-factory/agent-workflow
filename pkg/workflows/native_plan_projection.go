package workflows

import (
	"context"
	"path/filepath"
)

// NativePlanStructuralControls are the actual configured engine's pure control
// checks. They must not discover credentials, pin runtimes or perform preflight.
// Supplying callbacks confers no authority to execute or restore a workflow.
type NativePlanStructuralControls struct {
	Task   func(*AgentDefinition) (*AgentDefinition, error)
	Output func(*AgentOutputContract) error
	Skill  func(*SkillInvocation) (*SkillInvocation, error)
}

// VerifySnapshot compares only source-derived workflow definitions/hashes,
// supplied inputs, entry skill identities and static reusable ancestry. It is a
// partial error-only structural check, not an execution admission assertion.
// The actual engine must separately verify its build/policy, roles, execution,
// orchestration/effect fields and retained ownership before any activation.
// No active Run/Resume path consumes this partial foundation.
func (c *NativePlanCapture) VerifySnapshot(ctx context.Context, entry string, run Run, snap Snapshot, controls NativePlanStructuralControls) error {
	if c == nil || controls.Task == nil || controls.Output == nil || controls.Skill == nil || ctx.Err() != nil {
		return nativePlanInvalid()
	}
	plan, err := c.Inspect(ctx, entry)
	if err != nil {
		return nativePlanInvalid()
	}
	for _, task := range plan.Tasks {
		if task.Reason != "" {
			return nativePlanInvalid()
		}
	}
	origin := nativeString(snap.Metadata, "origin_run_id")
	if len(origin) != 32 || !hexID(origin) {
		return nativePlanInvalid()
	}
	ids := make([]string, len(plan.calls))
	var occurrence *nativePlanInvocation
	for i := range plan.calls {
		call := &plan.calls[i]
		ids[i] = origin
		if call.parent >= 0 {
			ids[i] = reusableChildID(ids[call.parent], call.job, 0)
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
		} else if edge := snap.ReusableInvocation; edge == nil || edge.ParentRunID != ids[call.parent] || edge.JobID != call.job || edge.Iteration != 0 {
			return nativePlanInvalid()
		}
		occurrence = call
	}
	if occurrence == nil {
		return nativePlanInvalid()
	}
	all, sources, err := c.executionProjection(ctx, entry, origin, controls)
	if err != nil {
		return nativePlanInvalid()
	}
	req := RunRequest{Inputs: occurrence.inputs}
	if occurrence.parent < 0 {
		req.skillInputs = SkillInputIdentities(sources)
	} // execute's reusable childReq deliberately has no entry SkillInputs.
	expected, err := snapshotFor(all, req, nil, 0)
	if err != nil {
		return nativePlanInvalid()
	}
	// Compare the production JSON representation, including omitempty fields
	// and precise JSON numbers, without treating other snapshot fields as proof.
	project := func(s Snapshot) any {
		return struct {
			Definitions map[string]*Workflow `json:"definitions"`
			Hashes      map[string]string    `json:"hashes"`
			Inputs      map[string]any       `json:"inputs,omitempty"`
			Skills      map[string]string    `json:"skill_inputs,omitempty"`
		}{s.Definitions, s.Hashes, s.Inputs, s.SkillInputs}
	}
	if !JSONValuesEqual(project(expected), project(snap)) {
		return nativePlanInvalid()
	}
	return nil
}

// executionProjection is shared by exact snapshot verification and fresh bound
// execution. It derives only from the immutable capture and pure engine controls.
func (c *NativePlanCapture) executionProjection(ctx context.Context, entry, origin string, controls NativePlanStructuralControls) (map[string]*Workflow, map[string]*SkillSource, error) {
	if c == nil || ctx.Err() != nil || controls.Task == nil || controls.Output == nil || controls.Skill == nil {
		return nil, nil, nativePlanInvalid()
	}
	all, err := (&Executor{}).loadCaptured(ctx, c, entry, controls.Task, controls.Output)
	if err != nil {
		return nil, nil, nativePlanInvalid()
	}
	inputs, err := resolveInputs(all[entry].On.WorkflowCall, c.selection.Inputs, nil)
	if err != nil {
		return nil, nil, nativePlanInvalid()
	}
	sources, err := capturedPlanSkills(ctx, all[entry], inputs, c.sources, c.selection)
	if err != nil {
		return nil, nil, nativePlanInvalid()
	}
	err = admitSkillSteps(all, entry, sources, inputs, func() bool { return true }, func(source *SkillSource, selection *SkillSelection, _ bool) (*SkillBinding, error) {
		entries, err := projectSkillAssets(source, selection)
		if err != nil {
			return nil, err
		}
		bundle, _, _, err := describeAssetInputs(ctx, origin, entries)
		if err != nil {
			return nil, err
		}
		return skillBinding(source, bundle), nil
	}, func(step Step, w *Workflow, binding *SkillBinding, selection *SkillSelection, inputs map[string]any) (Step, error) {
		// An explicit absolute workspace prevents filepath.Abs from reading CWD.
		workspace := c.selection.Workspace
		if !filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace {
			return step, nativePlanInvalid()
		}
		ec := expressionContext{Inputs: inputs}
		plan, err := buildSkillInvocation(step, w, binding, selection, ec, func() (string, error) {
			return skillInvocationWorkspace(workspace, step, ec)
		})
		if err != nil {
			return step, err
		}
		assets := actionHash(binding.Assets)
		plan, err = controls.Skill(plan)
		if err != nil || plan == nil || actionHash(plan.Binding.Assets) != assets {
			return step, nativePlanInvalid()
		}
		plan.ID = skillPlanID(plan)
		step.With["workspace"], step.With["model"], step.Skill = plan.Workspace, plan.Model, plan
		return step, nil
	})
	if err != nil || ctx.Err() != nil {
		return nil, nil, nativePlanInvalid()
	}
	return all, sources, nil
}
