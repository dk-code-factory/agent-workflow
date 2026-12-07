package clirunner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Original recapture ownership chain, independent of the new opaque route.
func originalOpaqueRecapture51622(ctx context.Context, source *workflows.NativePlanCapture, config, entry string) (*capturedPlan, error) {
	if source == nil || !recordedPlanEngine() {
		return nil, invalidPlanVerification()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	record := source.Record()
	request := PlanAdmissionRequest{SchemaVersion: 1, Config: config, Workflow: entry,
		WorkspaceClassification: "nonsecret", Workspace: record.Selection.Workspace,
		Sources: record.Sources, InputsClassification: record.Selection.Classification,
		Inputs: record.Selection.Inputs, Skills: record.Selection.Skills, Envelope: record.Selection.Envelope, NativeRole: record.Selection.NativeRole}
	capture, err := capturePlan(ctx, request)
	if err != nil {
		return nil, planVerificationError(err)
	}
	return capture, nil
}

func opaqueSource(t *testing.T, request PlanAdmissionRequest) *workflows.NativePlanCapture {
	t.Helper()
	c, err := workflows.CaptureNativePlan(t.Context(), request.Sources, workflows.NativePlanSelection{Classification: request.InputsClassification, Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace, Envelope: request.Envelope, NativeRole: request.NativeRole})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func originalOpaqueRestore51622(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage) (*capturedPlan, error) {
	record, err := decodePlanVerificationRecord(raw)
	if err != nil || source == nil || !recordedPlanEngine() || !reflect.DeepEqual(record.Build, buildinfo.Metadata()) || record.SourceSHA256 != source.Identity() {
		return nil, invalidPlanVerification()
	}
	actual, err := originalOpaqueRecapture51622(ctx, source, record.Config, record.Workflow)
	if err != nil {
		return nil, planVerificationError(err)
	}
	if actual.identity != record.PlanSHA256 || actual.sources.Identity() != record.SourceSHA256 {
		return nil, invalidPlanVerification()
	}
	return actual, nil
}

func TestOpaqueComponentOriginalSourceOrderAndRefusals(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		for _, same := range []bool{false, true} {
			request := nativePlanFixture()
			request.InputsClassification = "nonsecret"
			request.Inputs = map[string]any{"mode": "root"}
			request.Sources = []PlanSource{
				{Classification: "nonsecret", Input: workflows.AssetInput{Path: "root.yml", Mode: 0600, Data: []byte("on: {workflow_call: {inputs: {mode: {type: string}}}}\njobs: {}\n")}},
				{Classification: "nonsecret", Input: workflows.AssetInput{Path: "selected.yml", Mode: 0600, Data: []byte("on: {workflow_call: {inputs: {mode: {type: number}}}}\njobs: {}\n")}},
			}
			request.Workflow = "root.yml"
			if reverse {
				request.Sources[0], request.Sources[1] = request.Sources[1], request.Sources[0]
			}
			source := opaqueSource(t, request)
			capture := &capturedPlan{request: request, sources: source}
			query := workflows.HelperComponentSelection{Workflow: "selected.yml", Classification: "nonsecret", Inputs: map[string]any{"mode": "wrong-number"}}
			if same {
				query.Workflow = "root.yml"
			}
			for stop := 0; stop < 12; stop++ {
				oldctx := &opaqueComponentContext{Context: t.Context(), stop: stop}
				newctx := &opaqueComponentContext{Context: t.Context(), stop: stop}
				x, y, oldErr := originalOpaqueComponentInputs51622(oldctx, capture, query)
				actual := *capture
				actual.request.Sources = nil
				a, b, newErr := resolveCapturedComponentInputs(newctx, &actual, query)
				if fmt.Sprint(oldErr) != fmt.Sprint(newErr) || oldctx.calls != newctx.calls || !reflect.DeepEqual(x, a) || !reflect.DeepEqual(y, b) {
					t.Fatal("source order/error/cancel precedence changed", reverse, same, stop, oldErr, newErr, oldctx.calls, newctx.calls)
				}
			}
		}
	}
}

type opaqueComponentContext struct {
	context.Context
	calls, stop int
}

func (c *opaqueComponentContext) Err() error {
	c.calls++
	if c.stop > 0 && c.calls >= c.stop {
		return context.Canceled
	}
	return c.Context.Err()
}

func originalOpaqueComponentInputs51622(ctx context.Context, capture *capturedPlan, selected workflows.HelperComponentSelection) (original, requested map[string]any, err error) {
	for _, entry := range capture.request.Sources {
		if entry.Input.Path == capture.request.Workflow {
			original, err = workflows.ResolveNativeComponentInputs(ctx, entry.Input.Data, capture.request.InputsClassification, capture.request.Inputs)
			if err != nil {
				return nil, nil, err
			}
		}
		if entry.Input.Path == selected.Workflow {
			requested, err = workflows.ResolveNativeComponentInputs(ctx, entry.Input.Data, selected.Classification, selected.Inputs)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	return original, requested, nil
}

func TestOpaqueComponentIndependentWholeOriginalOracle(t *testing.T) {
	requireOwnedRecordedBuild(t)
	runner, bound, selected := retainedComponentFixture(t)
	for _, variant := range []string{"ordinary", "missing", "foreign", "classification", "input"} {
		query := selected
		switch variant {
		case "missing":
			query.Workflow = "missing.yml"
		case "foreign":
			query.Workflow = "workflows/foreign.yml"
		case "classification":
			query.Classification = "secret"
		case "input":
			query.Inputs = map[string]any{"mode": nil}
		}
		x, oldErr := runner.originalOpaqueComponent51622(t.Context(), bound.Capture, bound.Engine, query, false)
		y, newErr := runner.inspectNativePlanComponentControls(t.Context(), bound.Capture, bound.Engine, query, false)
		if fmt.Sprint(oldErr) != fmt.Sprint(newErr) || !reflect.DeepEqual(x, y) {
			t.Fatal("component controls/refusal differs", variant, oldErr, newErr, x, y)
		}
	}
}

func TestOpaqueRecaptureIndependentOriginalFullGraphs(t *testing.T) {
	requireOwnedRecordedBuild(t)
	for i, fixture := range []func() PlanAdmissionRequest{nativePlanFixture, selectedSkillPlanFixture, reusableCatalogPlanFixture, ownedSecretMappingFixture} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			request := fixture()
			source := opaqueSource(t, request)
			before := source.Record()
			old, err := originalOpaqueRecapture51622(t.Context(), source, request.Config, request.Workflow)
			if err != nil {
				t.Fatal(err)
			}
			got, err := recapturePlanVerification(t.Context(), source, request.Config, request.Workflow)
			if err != nil {
				t.Fatal(err)
			}
			if got.sources == source || len(got.request.Sources) != 0 {
				t.Fatal("opaque operation retained old observation or materialized whole-source export")
			}
			a, err := json.Marshal(old.record())
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(got.record())
			if err != nil || !bytes.Equal(a, b) {
				t.Fatal("complete durable record differs", err)
			}
			x, err := old.sources.Inspect(t.Context(), request.Workflow)
			if err != nil {
				t.Fatal(err)
			}
			y, err := got.sources.Inspect(t.Context(), request.Workflow)
			if err != nil || !reflect.DeepEqual(x, y) {
				t.Fatal("complete original graph differs", err)
			}
			xc, xr, xp, err := (&Runner{Workspace: request.Workspace}).nativePlanControls(old)
			_ = xc
			_ = xr
			_ = xp
			// Configured-runner comparison is independently required, not an opaque
			// capture success flag; a foreign empty runner must still refuse.
			if err == nil {
				t.Fatal("opaque capture bypassed configured runner")
			}
			view := got.record()
			view.Request.Sources[0].Input.Data[0] ^= 1
			request.Sources[0].Input.Data[0] ^= 1
			if !reflect.DeepEqual(before, source.Record()) || !reflect.DeepEqual(before, got.sources.Record()) {
				t.Fatal("private buffers escaped into request/record")
			}
			again, err := recapturePlanVerification(t.Context(), source, request.Config, request.Workflow)
			if err != nil || again == got || again.sources == got.sources {
				t.Fatal("independent verification reused its result", err)
			}
		})
	}
}

func TestOpaqueRecapturePublicCallerFencesAndInjuries(t *testing.T) {
	requireOwnedRecordedBuild(t)
	for _, variant := range []string{"wrong-config", "wrong-workflow", "wrong-source", "cancel"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			source := opaqueSource(t, request)
			ctx := t.Context()
			switch variant {
			case "wrong-config":
				request.Config = "foreign.yaml"
			case "wrong-workflow":
				request.Workflow = "workflows/foreign.yml"
			case "wrong-source":
				record := source.Record()
				found := false
				for i := range record.Sources {
					if record.Sources[i].Input.Path == request.Config {
						found = true
						record.Sources[i].Input.Data = []byte("malformed")
					}
				}
				if !found {
					t.Fatal("original config mutation target is absent")
				}
				var err error
				source, err = workflows.CaptureNativePlan(ctx, record.Sources, record.Selection)
				if err != nil {
					t.Fatal(err)
				}
			case "cancel":
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			}
			old, oldErr := originalOpaqueRecapture51622(ctx, source, request.Config, request.Workflow)
			got, newErr := recapturePlanVerification(ctx, source, request.Config, request.Workflow)
			if old != nil || got != nil || oldErr == nil || newErr == nil || oldErr.Error() != newErr.Error() {
				t.Fatal("original refusal changed", oldErr, newErr)
			}
		})
	}
}

func TestOpaqueRecaptureWholeOriginalCancellationAndErrorOrder(t *testing.T) {
	requireOwnedRecordedBuild(t)
	for _, fixture := range []func() PlanAdmissionRequest{nativePlanFixture, selectedSkillPlanFixture, reusableCatalogPlanFixture, func() PlanAdmissionRequest {
		request := nativePlanFixture()
		request.Sources = []PlanSource{{Classification: "nonsecret", Input: workflows.AssetInput{Path: request.Config, Mode: 0600, Data: []byte("invalid-config")}}}
		return request
	}} {
		request := fixture()
		source := opaqueSource(t, request)
		baseline := &opaqueComponentContext{Context: t.Context()}
		_, _ = originalOpaqueRecapture51622(baseline, source, request.Config, request.Workflow)
		for stop := 1; stop <= baseline.calls+1; stop++ {
			oldctx := &opaqueComponentContext{Context: t.Context(), stop: stop}
			newctx := &opaqueComponentContext{Context: t.Context(), stop: stop}
			old, oldErr := originalOpaqueRecapture51622(oldctx, source, request.Config, request.Workflow)
			got, newErr := recapturePlanVerification(newctx, source, request.Config, request.Workflow)
			if fmt.Sprint(oldErr) != fmt.Sprint(newErr) || oldctx.calls != newctx.calls || (old == nil) != (got == nil) {
				t.Fatal("whole recapture cancellation/error observation order changed", request.Workflow, len(request.Sources), stop, oldErr, newErr, oldctx.calls, newctx.calls)
			}
			if old != nil && !reflect.DeepEqual(old.record(), got.record()) {
				t.Fatal("whole recapture observation result changed", stop)
			}
		}
	}
}

// Literal original component source traversal at actual parent51622.
func (r *Runner) originalOpaqueComponent51622(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, selected workflows.HelperComponentSelection, selectedSkills bool) (*workflows.NativeComponentControls, error) {
	capture, err := originalOpaqueRestore51622(ctx, source, raw)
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
		if !selectedSkills && selected.Step > 0 && selected.Step <= len(job.Steps) && job.Steps[selected.Step-1].With["skill"] != nil {
			return nil, fmt.Errorf("helper_component_skills_unsupported")
		}
	}
	component := workflows.NativeComponentSelection{Workflow: selected.Workflow, Job: selected.Job, Step: selected.Step, Classification: selected.Classification, Inputs: selected.Inputs}
	if selectedSkills {
		// Resolve the captured root's original defaults, then require the component
		// query to carry exactly those original skill references. Directory strings
		// in helper inputs cannot remap an already captured source prefix.
		var original, requested map[string]any
		for _, entry := range capture.request.Sources {
			if entry.Input.Path == capture.request.Workflow {
				original, err = workflows.ResolveNativeComponentInputs(ctx, entry.Input.Data, capture.request.InputsClassification, capture.request.Inputs)
				if err != nil {
					return nil, err
				}
			}
			if entry.Input.Path == selected.Workflow {
				requested, err = workflows.ResolveNativeComponentInputs(ctx, entry.Input.Data, selected.Classification, selected.Inputs)
				if err != nil {
					return nil, err
				}
			}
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
