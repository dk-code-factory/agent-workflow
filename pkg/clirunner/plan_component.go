package clirunner

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Only the requested file escapes as an owning copy. A captured directory
// preserves the original source-loop's empty-byte parse/refusal behavior.
func capturedPlanSource(capture *capturedPlan, ref string) ([]byte, bool) {
	if data, ok := capture.sources.ReadFile(ref); ok {
		return data, true
	}
	for _, entry := range capture.sources.SourceManifest().Entries {
		if entry.Path == ref {
			return nil, true
		}
	}
	return nil, false
}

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
	return r.inspectNativePlanComponentControls(ctx, source, raw, selected, false)
}

// InspectNativePlanSelectedComponentControls admits no caller source mapping.
// The original verified capture supplies every selected-skill source.
func (r *Runner) InspectNativePlanSelectedComponentControls(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, selected workflows.HelperComponentSelection) (*workflows.NativeComponentControls, error) {
	return r.inspectNativePlanComponentControls(ctx, source, raw, selected, true)
}

func (r *Runner) inspectNativePlanComponentControls(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, selected workflows.HelperComponentSelection, selectedSkills bool) (*workflows.NativeComponentControls, error) {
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
	if data, ok := capturedPlanSource(capture, selected.Workflow); ok {
		workflow, parseErr := workflows.Parse(data)
		if parseErr != nil {
			return nil, parseErr
		}
		job := workflow.Jobs[selected.Job]
		if !selectedSkills && selected.Step > 0 && selected.Step <= len(job.Steps) && job.Steps[selected.Step-1].With["skill"] != nil {
			return nil, fmt.Errorf("helper_component_skills_unsupported")
		}
	}
	component := workflows.NativeComponentSelection{Workflow: selected.Workflow, Job: selected.Job, Step: selected.Step, Classification: selected.Classification, Inputs: selected.Inputs}
	if selectedSkills {
		// Resolve the captured root's original defaults, then require the component
		// query to carry exactly those original skill references. Directory strings
		// in helper inputs cannot remap an already captured source prefix.
		original, requested, resolveErr := resolveCapturedComponentInputs(ctx, capture, selected)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if len(capture.request.Skills) == 0 || original == nil || requested == nil {
			return nil, fmt.Errorf("helper_selected_component_sources_unavailable")
		}
		for _, skill := range capture.request.Skills {
			expected, present := original[skill.Input]
			actual, provided := requested[skill.Input]
			if !present || !provided || !workflows.JSONValuesEqual(expected, actual) {
				return nil, fmt.Errorf("helper_selected_component_source_mapping_differs")
			}
		}
		component.Skills = append([]workflows.NativePlanSkill{}, capture.request.Skills...)
	}
	inspection, _ := inspectPlanCapture(ctx, capture.sources, capture.request.Config, capture.request.Workflow, buildinfo.Metadata(), &component)
	report := inspection.report
	report.Identity = ""
	report.Kind = "native-component-controls-v1"
	report.SelectionBinding = "captured-component-controls-only"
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
	// The baseline operation never admits selected-skill bindings.
	if !selectedSkills && (o.Skill != "none" && o.Reason == "" || o.SelectedSkill != nil) {
		return nil, fmt.Errorf("helper_component_skills_unsupported")
	}
	if o.Status != "admitted" {
		return result, nil
	}
	if selectedSkills {
		skill := o.SelectedSkill
		if o.Skill != "selected" || skill == nil || skill.Identity == "" || skill.BindingRef == "" || skill.Profile == "" || skill.ArgumentsDigest == "" || skill.ChildrenDigest == "" {
			return nil, fmt.Errorf("helper_selected_component_evidence_incomplete")
		}
		result.SelectedSkill = &workflows.NativeSelectedSkillControls{Identity: skill.Identity, BindingRef: skill.BindingRef, Profile: skill.Profile, ArgumentsDigest: skill.ArgumentsDigest, ChildrenDigest: skill.ChildrenDigest, Resources: append([]string{}, skill.Resources...), EffectiveTools: append([]string{}, skill.EffectiveTools...), ResolvedEffort: skill.ResolvedEffort, ContinuationRequiresEvidence: skill.ContinuationRequiresEvidence}
	}
	result.DefinitionSHA256, result.DefinitionDigest, result.OutputDigest = o.DefinitionSHA256, o.DefinitionDigest, o.OutputDigest
	result.EffectiveControls = &workflows.NativeComponentEffectiveControls{Model: o.Model, Effort: o.Effort, EffortProfile: o.EffortProfile, NativeTools: append([]string{}, o.NativeTools...), BrokerGrants: append([]workflows.ToolGrant{}, o.BrokerGrants...), Turns: o.Turns, TurnCeiling: o.TurnCeiling, FormattingTool: o.FormattingTool}
	if o.ReuseEvidence != nil && o.ReuseEvidence.Status == "admitted" && ((!selectedSkills && o.ReuseEvidence.SkillStatus == "none") || (selectedSkills && o.ReuseEvidence.SkillStatus == "admitted" && o.ReuseEvidence.SkillIdentity != "")) {
		result.Status, result.Scoped = "controls_admitted", o.ReuseEvidence
	} else if o.ReuseEvidence != nil {
		result.Reason = o.ReuseEvidence.Reason
	}
	return result, nil
}

// Resolve in the original source order, including root==selected, to preserve
// input refusal and cancellation precedence without exporting all source bytes.
func resolveCapturedComponentInputs(ctx context.Context, capture *capturedPlan, selected workflows.HelperComponentSelection) (original, requested map[string]any, err error) {
	for _, ref := range capture.sources.SourcePaths() {
		if ref == capture.request.Workflow {
			data, _ := capturedPlanSource(capture, ref)
			original, err = workflows.ResolveNativeComponentInputs(ctx, data, capture.request.InputsClassification, capture.request.Inputs)
			if err != nil {
				return nil, nil, err
			}
		}
		if ref == selected.Workflow {
			data, _ := capturedPlanSource(capture, ref)
			requested, err = workflows.ResolveNativeComponentInputs(ctx, data, selected.Classification, selected.Inputs)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	return original, requested, nil
}
