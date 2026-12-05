package clirunner

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// InspectComponentControls admits only effective controls of one captured
// component. It deliberately provides no legacy plan/execution identity and
// does not validate the task's message, payload, claim or workflow readiness.
func InspectComponentControls(ctx context.Context, request PlanAdmissionRequest, component workflows.NativeComponentSelection) PlanAdmissionReport {
	report := inspectPlanSelectionComponent(ctx, request, buildinfo.Metadata(), false, &component)
	report.Identity = ""
	report.Kind = "native-component-controls-v1"
	report.SelectionBinding = "captured-component-controls-only"
	return report
}

// InspectNativePlanComponentControls reads only the caller's verified retained
// capture. Unlike the public cold RPC it accepts no package paths or provenance.
func (r *Runner) InspectNativePlanComponentControls(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, selected workflows.HelperComponentSelection) (*workflows.NativeComponentControls, error) {
	capture, err := restorePlanVerification(ctx, source, raw)
	if err != nil {
		return nil, planVerificationError(err)
	}
	// Reuse the actual configured engine comparison; a valid record alone cannot
	// replace this executor's role/runtime configuration.
	if _, _, _, err = r.nativePlanControls(capture); err != nil {
		return nil, err
	}
	selected.Inputs, err = workflows.OwnNativeComponentInputs(selected.Classification, selected.Inputs)
	if err != nil {
		return nil, err
	}
	// The baseline channel accepts no selected-skill source authority. Reject
	// authored skill selectors even when the current selection would be absent.
	for _, source := range capture.request.Sources {
		if source.Input.Path != selected.Workflow {
			continue
		}
		workflow, parseErr := workflows.Parse(source.Input.Data)
		if parseErr != nil {
			return nil, parseErr
		}
		job := workflow.Jobs[selected.Job]
		if selected.Step > 0 && selected.Step <= len(job.Steps) && job.Steps[selected.Step-1].With["skill"] != nil {
			return nil, fmt.Errorf("helper_component_skills_unsupported")
		}
	}
	component := workflows.NativeComponentSelection{Workflow: selected.Workflow, Job: selected.Job, Step: selected.Step, Classification: selected.Classification, Inputs: selected.Inputs}
	report := InspectComponentControls(ctx, capture.request, component)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := &workflows.NativeComponentControls{Status: "unsupported", SelectedRole: report.SelectedRole, SelectedRuntime: report.SelectedRuntime}
	if report.EngineIdentity != "verified_from_build_metadata" {
		return nil, invalidPlanVerification()
	}
	if len(report.Occurrences) != 1 {
		if len(report.Diagnostics) != 0 {
			result.Reason = report.Diagnostics[0]
		}
		return result, nil
	}
	o := report.Occurrences[0]
	result.Reason = o.Reason
	if o.Status == "pending" {
		result.Status = "pending"
	}
	if o.Reason == "component_inactive" {
		result.Status = "inactive"
	}
	// Baseline only. Do not invent skill sources or promote a partial binding.
	if o.Skill != "none" && o.Reason == "" || o.SelectedSkill != nil {
		return nil, fmt.Errorf("helper_component_skills_unsupported")
	}
	if o.Status != "admitted" {
		return result, nil
	}
	result.DefinitionSHA256, result.DefinitionDigest, result.OutputDigest = o.DefinitionSHA256, o.DefinitionDigest, o.OutputDigest
	result.EffectiveControls = &workflows.NativeComponentEffectiveControls{Model: o.Model, Effort: o.Effort, EffortProfile: o.EffortProfile, NativeTools: append([]string{}, o.NativeTools...), BrokerGrants: append([]workflows.ToolGrant{}, o.BrokerGrants...), Turns: o.Turns, TurnCeiling: o.TurnCeiling, FormattingTool: o.FormattingTool}
	if o.ReuseEvidence != nil && o.ReuseEvidence.Status == "admitted" && o.ReuseEvidence.SkillStatus == "none" {
		result.Status, result.Scoped = "controls_admitted", o.ReuseEvidence
	} else if o.ReuseEvidence != nil {
		result.Reason = o.ReuseEvidence.Reason
	}
	return result, nil
}
