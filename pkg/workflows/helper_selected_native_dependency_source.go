package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
)

// The immutable source and original occurrence pin authenticate a registration;
// a dispatch/worker hash by itself cannot supply source or constructor authority.
func (s *taskStateService) selectedNativeSource(ctx context.Context, view *helperNativeContinuationView, frame *selectedNativeFrame, worker Worker, engineRaw json.RawMessage) error {
	fail := func() error { return fmt.Errorf("selected dependency source occurrence differs") }
	attempt := frame.selected
	run, snap, err := view.checkpoint(attempt.RunID)
	if err != nil {
		return err
	}
	w := snap.Definitions[run.WorkflowRef]
	if w == nil || run.WorkflowRef != view.current.OriginalAction.Workflow {
		return fail()
	}
	job, ok := w.Jobs[attempt.JobID]
	if !ok {
		return fail()
	}
	var source *Step
	for i := range job.Steps {
		if job.Steps[i].ID == attempt.StepID {
			if source != nil {
				return fail()
			}
			copy := job.Steps[i]
			copy.With = cloneJSONMap(copy.With)
			source = &copy
		}
	}
	if source == nil || worker.Skill == nil || worker.Skill.ID != skillPlanID(worker.Skill) {
		return fail()
	}
	key := skillOccurrencePrefix + actionHash([]any{attempt.JobID, attempt.StepID, attempt.Iteration})
	logical := nativeString(snap.Metadata, "iteration_logical_run_id")
	rows := frame.rows["skill_occurrence"]
	if len(rows) == 0 {
		return fail()
	}
	var pinned *skillOccurrence
	previousRowID := int64(0)
	for _, row := range rows {
		rowID, err := strconv.ParseInt(row.Key, 10, 64)
		if err != nil || rowID <= previousRowID {
			return fail()
		}
		previousRowID = rowID
		var plan IterationPlan
		if decodeJSONWithNumbers(row.Raw, &plan) != nil || row.Meta != continuationMeta(plan.RunID, plan.JobID) || plan.JobID != key || plan.ResolvedBound != 0 {
			return fail()
		}
		owner, ownerSnap, err := view.checkpoint(plan.RunID)
		if err != nil {
			return err
		}
		if owner.OriginID != run.OriginID || owner.NativePlanSHA != run.NativePlanSHA || owner.WorkflowRef != run.WorkflowRef || logical == "" && owner.ID != run.ID || logical != "" && nativeString(ownerSnap.Metadata, "iteration_logical_run_id") != logical {
			return fail()
		}
		occurrence, err := decodeSkillOccurrence(plan)
		if err != nil || plan.Items[0].Item != nil {
			return fail()
		}
		if actionHash(occurrence.Skill) != actionHash(worker.Skill) || NativeTaskDefinitionIdentity(occurrence.Definition) != NativeTaskDefinitionIdentity(worker.Definition) {
			return fail()
		}
		if pinned == nil {
			copy := occurrence
			pinned = &copy
		}
	}
	if source.Skill != nil {
		if actionHash(source.Skill) != actionHash(pinned.Skill) || NativeTaskDefinitionIdentity(source.Definition) != NativeTaskDefinitionIdentity(pinned.Definition) {
			return fail()
		}
		return ctx.Err()
	}
	if len(source.SkillAdmissions) == 0 {
		return fail()
	}
	inputs, err := continuationInputs(ctx, w, snap)
	if err != nil {
		return err
	}
	needs := map[string]JobExecution{}
	for _, name := range job.Needs {
		value, exists := run.Jobs[name]
		if !exists {
			return fail()
		}
		needs[name] = value
	}
	ec := expressionContext{Inputs: inputs, Event: snap.Event, Metadata: snap.Metadata, RunID: run.ID, JobID: attempt.JobID, IterationNumber: attempt.Iteration, Iteration: map[string]any{"number": attempt.Iteration}, Needs: needs, Steps: run.Jobs[attempt.JobID].Steps, Jobs: run.Jobs}
	text, err := newNativePlanSkillText(ctx).newContext(inputs)
	if err != nil {
		return err
	}
	ec.skillText = text
	selection, err := parseSkillSelection(source.With["skill"])
	if err != nil {
		return err
	}
	binding := selectedSkillInputBinding(source.SkillAdmissions, inputs[selection.Input])
	if binding == nil {
		return fail()
	}
	if len(source.Definitions) != 0 {
		choice, err := renderValue(source.With["agent"], ec)
		if err != nil {
			return err
		}
		values, ok := choice.(map[string]any)
		if !ok {
			return fail()
		}
		source.Definition, ok = selectedAgentDefinition(source.Definitions, values["select"])
		if !ok {
			return fail()
		}
	}
	if source.Definition == nil || NativeTaskDefinitionIdentity(source.Definition) != NativeTaskDefinitionIdentity(pinned.Definition) {
		return fail()
	}
	expected, err := buildSkillInvocation(*source, w, binding, selection, ec, func() (string, error) {
		declared, err := skillInvocationWorkspaceText(*source, ec)
		if err != nil {
			return "", err
		}
		workspace := view.capture.selection.Workspace
		if !filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace {
			return "", nativePlanInvalid()
		}
		return text.workspace(workspace, declared)
	})
	if err != nil {
		return err
	}
	engine, ok := s.executor.Agents.(NativePlanEngine)
	if !ok {
		return fail()
	}
	controls, _, _, err := engine.NativePlanControls(ctx, view.capture, engineRaw)
	if err != nil {
		return err
	}
	if controls.Skill == nil {
		return fail()
	}
	assets := actionHash(expected.Binding.Assets)
	expected, err = controls.Skill(expected)
	if err != nil {
		return err
	}
	if expected == nil || actionHash(expected.Binding.Assets) != assets {
		return fail()
	}
	if logical == "" {
		logical = run.ID
	}
	expected.Occurrence = actionHash([]any{logical, attempt.JobID, attempt.StepID, attempt.Iteration, source.Definition})
	expected.ID = skillPlanID(expected)
	if actionHash(expected) != actionHash(pinned.Skill) {
		return fail()
	}
	return ctx.Err()
}
