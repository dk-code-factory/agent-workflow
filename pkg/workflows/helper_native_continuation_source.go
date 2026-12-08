package workflows

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

var nativeContinuationProducerExpression = regexp.MustCompile(`^\$\{\{\s*needs\.([A-Za-z_][A-Za-z0-9_-]*)\.outputs\.agent\s*\}\}$`)

type nativeContinuationSelection struct {
	helper     HelperActionCoordinate
	parent     HelperNativeContinuationParent
	producer   HelperNativeContinuationCoordinate
	next       HelperNativeContinuationCoordinate
	history    []HelperNativeContinuationCoordinate
	inputs     map[string]any
	workflow   *Workflow
	step       Step
	definition *AgentDefinition
	selected   bool
	accepted   bool
}

// Consume only private bytes owned by the fully verified family pass. Decoding
// a new SQL SELECT here would permit a changed-then-restored checkpoint to lend
// an unverified output graph to the otherwise valid final row fence.
func (v *helperNativeContinuationView) checkpoint(id string) (*Run, Snapshot, error) {
	row, ok := v.family.rows[id]
	if !ok {
		return nil, Snapshot{}, nativePlanInvalid()
	}
	return decodeNativePlanCheckpoint(row.record, row.snapshot, row.generation, row.owner, true)
}

func continuationInputs(ctx context.Context, w *Workflow, snap Snapshot) (map[string]any, error) {
	m := newNativePlanInputMaterialization(ctx)
	m.allowSecretRefs = true
	return m.resolveInputs(w.On.WorkflowCall, snap.Inputs)
}

func continuationExpression(value any, expected string) bool {
	text, ok := value.(string)
	return ok && strings.Join(strings.Fields(text), "") == "${{"+expected+"}}"
}

func selectNativeContinuation(ctx context.Context, view *helperNativeContinuationView) (*nativeContinuationSelection, error) {
	return selectNativeContinuationKind(ctx, view, false)
}

func selectNativeContinuationKind(ctx context.Context, view *helperNativeContinuationView, selected bool) (*nativeContinuationSelection, error) {
	fail := func() (*nativeContinuationSelection, error) {
		return nil, fmt.Errorf("native continuation has no unique original captured producer edge")
	}
	a := view.current.OriginalAction
	run, snap, err := view.checkpoint(a.RunID)
	if err != nil {
		return nil, err
	}
	edge := snap.ReusableInvocation
	if edge == nil || edge.ParentRunID == "" || edge.Iteration < 1 || run.ID != reusableChildID(edge.ParentRunID, edge.JobID, edge.Iteration) {
		return fail()
	}
	parent, parentSnap, err := view.checkpoint(edge.ParentRunID)
	if err != nil {
		return nil, err
	}
	w, pw := snap.Definitions[run.WorkflowRef], parentSnap.Definitions[parent.WorkflowRef]
	if w == nil || pw == nil || run.WorkflowRef != a.Workflow {
		return fail()
	}
	call, ok := pw.Jobs[edge.JobID]
	if !ok || call.Uses != run.WorkflowRef || call.ForEach != nil || call.Repeat == nil || call.Repeat.MaxAttemptsExpression != "" || edge.Iteration > call.Repeat.MaxAttempts {
		return fail()
	}
	expression, ok := call.With["agent"].(string)
	if !ok {
		return fail()
	}
	match := nativeContinuationProducerExpression.FindStringSubmatch(strings.TrimSpace(expression))
	if len(match) != 2 {
		return fail()
	}
	producerID := match[1]
	if producerID == edge.JobID || !containsString(call.Needs, producerID) {
		return fail()
	}
	producerCall, ok := pw.Jobs[producerID]
	committed, exists := parent.Jobs[producerID]
	if !ok || !exists || producerCall.Uses != run.WorkflowRef || producerCall.Repeat != nil || producerCall.ForEach != nil || committed.Status != RunStatusSucceeded || committed.Error != "" || committed.UnsafeFailureClass != "" || committed.WorkerUnsafeFailureClass != "" || committed.ChildRunID != reusableChildID(parent.ID, producerID, 1) || len(committed.Items) != 0 {
		return fail()
	}
	producer, producerSnap, err := view.checkpoint(committed.ChildRunID)
	if err != nil {
		return nil, err
	}
	if producer.Status != RunStatusSucceeded || producer.WorkflowRef != run.WorkflowRef || producerSnap.ReusableInvocation == nil || *producerSnap.ReusableInvocation != (reusableInvocation{parent.ID, producerID, 1}) {
		return fail()
	}
	inputs, err := continuationInputs(ctx, w, snap)
	if err != nil {
		return nil, err
	}
	round, roundErr := agentTaskTurns(inputs["round"])
	producerInputs, producerErr := continuationInputs(ctx, w, producerSnap)
	if roundErr != nil || round != edge.Iteration || producerErr != nil || producerInputs["mode"] != "initial" {
		return fail()
	}
	for _, name := range []string{"plan", "claim", "publication", "turns"} {
		if actionHash(inputs[name]) != actionHash(producerInputs[name]) {
			return fail()
		}
	}
	if inputs["mode"] != "checklist" || inputs["agent"] == "" || inputs["agent"] != committed.Outputs["agent"] || !continuationExpression(call.With["round"], "iteration.number") || call.With["mode"] != "checklist" {
		return fail()
	}
	helperJob := a.JobID
	accepted := false
	if selected {
		actual, exists := w.Jobs[a.JobID]
		if !exists || actual.Uses != "" || actual.ForEach != nil || actual.Repeat != nil || len(actual.Steps) != 1 {
			return fail()
		}
		hs := actual.Steps[0]
		if stepID(hs, 0) != a.StepID || hs.Protocol != ContainerActionV1 || len(hs.Argv) == 0 {
			return fail()
		}
		if hs.Argv[len(hs.Argv)-1] == "native_accept" {
			accepted = true
			if len(hs.Input) != 6 {
				return fail()
			}
			for _, name := range []string{"plan", "claim", "mode", "round", "publication"} {
				if !continuationExpression(hs.Input[name], "inputs."+name) {
					return fail()
				}
			}
			results, ok := hs.Input["results"].(map[string]any)
			if !ok || len(results) != len(actual.Needs) {
				return fail()
			}
			for _, name := range actual.Needs {
				value, ok := results[name].(map[string]any)
				if !ok || len(value) != 2 || !continuationExpression(value["status"], "needs."+name+".status") || !continuationExpression(value["output"], "needs."+name+".outputs") {
					return fail()
				}
			}
			helperJob = ""
			for name, job := range w.Jobs {
				if len(job.Steps) == 1 && len(job.Steps[0].Argv) > 0 && job.Steps[0].Argv[len(job.Steps[0].Argv)-1] == "check_prepare" {
					if helperJob != "" {
						return fail()
					}
					helperJob = name
				}
			}
			if helperJob == "" {
				return fail()
			}
		} else if hs.Argv[len(hs.Argv)-1] != "check_prepare" {
			return fail()
		}
	}
	// The actual action's captured flat input has no worker selector beyond the
	// original workflow input. Application plan/claim/publication stay opaque.
	helper, ok := w.Jobs[helperJob]
	if !ok || helper.Uses != "" || helper.ForEach != nil || helper.Repeat != nil || len(helper.Needs) != 0 || len(helper.Steps) != 1 {
		return fail()
	}
	hs := helper.Steps[0]
	if !accepted && stepID(hs, 0) != a.StepID || hs.Protocol != ContainerActionV1 || len(hs.Argv) == 0 || hs.Argv[len(hs.Argv)-1] != "check_prepare" || len(hs.Input) != 5 {
		return fail()
	}
	for _, name := range []string{"plan", "claim", "agent", "round", "publication"} {
		if !continuationExpression(hs.Input[name], "inputs."+name) {
			return fail()
		}
	}
	selection := &nativeContinuationSelection{helper: a, parent: HelperNativeContinuationParent{parent.WorkflowRef, parent.ID, edge.JobID, edge.Iteration}, inputs: inputs, workflow: w, selected: selected, accepted: accepted}
	for name, job := range w.Jobs {
		if !containsString(job.Needs, helperJob) {
			continue
		}
		if selection.next.RunID != "" || job.Uses != "" || job.ForEach != nil || job.Repeat != nil || len(job.Steps) != 1 || job.Steps[0].Uses != "agent/run" {
			return fail()
		}
		step := job.Steps[0]
		active, guardErr := evalIf(job.If, expressionContext{Inputs: inputs})
		if guardErr != nil || !active {
			return fail()
		}
		active, guardErr = evalIf(step.If, expressionContext{Inputs: inputs})
		if guardErr != nil || !active {
			return fail()
		}
		if !continuationExpression(step.With["agent"], "inputs.agent") || step.Definition != nil || len(step.Definitions) != 0 || step.Skill != nil || len(step.Parallel) != 0 || len(step.Sequence) != 0 {
			return fail()
		}
		for key := range step.With {
			if key != "agent" && key != "turns" && key != "prompt" && key != "input" && key != "output" {
				return fail()
			}
		}
		selection.next = HelperNativeContinuationCoordinate{run.WorkflowRef, run.ID, name, stepID(step, 0), 1}
		selection.step = step
	}
	if selection.next.RunID == "" {
		return fail()
	}
	// Initial definition-selected native occurrence is chosen from the actual
	// committed journal, not a workflow output or the newest matching worker.
	for name, job := range w.Jobs {
		for i, step := range job.Steps {
			if step.Uses != "agent/run" {
				continue
			}
			result, exists := producer.Jobs[name]
			if !exists || result.Status == RunStatusSkipped {
				continue
			}
			if selection.producer.RunID != "" || job.Uses != "" || job.ForEach != nil || job.Repeat != nil || len(job.Steps) != 1 || result.Status != RunStatusSucceeded || step.Definition == nil && len(step.Definitions) == 0 {
				return fail()
			}
			selection.producer = HelperNativeContinuationCoordinate{producer.WorkflowRef, producer.ID, name, stepID(step, i), 1}
			selection.definition = step.Definition
			if len(step.Definitions) != 0 {
				args, renderErr := renderValue(step.With["agent"], expressionContext{Inputs: producerInputs})
				choice, ok := args.(map[string]any)
				if renderErr != nil || !ok {
					return fail()
				}
				definition, ok := selectedAgentDefinition(step.Definitions, choice["select"])
				if !ok {
					return fail()
				}
				selection.definition = definition
			}
		}
	}
	if selection.producer.RunID == "" || selection.definition == nil {
		return fail()
	}
	selection.history = append(selection.history, selection.producer)
	for iteration := 1; iteration < edge.Iteration; iteration++ {
		id := reusableChildID(parent.ID, edge.JobID, iteration)
		prior, priorSnap, err := view.checkpoint(id)
		if err != nil {
			return nil, err
		}
		if prior.Status != RunStatusSucceeded || prior.WorkflowRef != run.WorkflowRef || priorSnap.ReusableInvocation == nil || *priorSnap.ReusableInvocation != (reusableInvocation{parent.ID, edge.JobID, iteration}) {
			return fail()
		}
		priorInputs, err := continuationInputs(ctx, w, priorSnap)
		priorRound, roundErr := agentTaskTurns(priorInputs["round"])
		if err != nil || roundErr != nil || priorRound != iteration || priorInputs["agent"] != inputs["agent"] || priorInputs["mode"] != "checklist" {
			return fail()
		}
		selection.history = append(selection.history, HelperNativeContinuationCoordinate{prior.WorkflowRef, id, selection.next.JobID, selection.next.StepID, 1})
	}
	if accepted {
		if !containsString(w.Jobs[a.JobID].Needs, selection.next.JobID) {
			return fail()
		}
		selection.history = append(selection.history, selection.next)
	}
	return selection, nil
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
