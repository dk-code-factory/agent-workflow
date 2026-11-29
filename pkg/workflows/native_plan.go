package workflows

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
)

// NativePlanSource explicitly classifies captured content before any public
// source digest or parsed definition can be returned.
type NativePlanSource struct {
	Classification string     `json:"classification"`
	Input          AssetInput `json:"input"`
}

// NativePlanTask describes one source occurrence, never a dispatched worker.
// Reason is a fixed diagnostic code; unsupported selections carry no definition.
type NativePlanTask struct {
	Coordinate        string
	Definition        *AgentDefinition
	Output            *AgentOutputContract
	Model             string
	Workspace         string
	Turns             int
	Reason            string
	SkillBinding      string
	Skill             *SkillInvocation
	SkillDefaultModel bool
	CatalogSelection  string
	CatalogMembers    []*AgentDefinition
}

// NativePlan is a bounded description of supplied bytes. It has no runtime,
// store, resolver or callback and cannot grant execution authority.
type NativePlan struct {
	Sources          *AssetBundle
	Tasks            []NativePlanTask
	skillProjections *nativePlanSkillProjections
}

// InspectNativePlan only reads supplied memory. Callers must establish that
// content is nonsecret before exposing its exact source digests. Reusable calls
// and dynamic selections remain explicitly unresolved here.
// Output contracts share a request-wide materialization allowance; over-limit
// occurrences remain present with the fixed output_materialization_limit reason.
func InspectNativePlan(ctx context.Context, sources []NativePlanSource, ref string, options ...NativePlanSelection) (*NativePlan, error) {
	selection, err := nativePlanSelection(options)
	if err != nil {
		return nil, err
	}
	if len(sources) > MaxHelperFiles {
		return nil, fmt.Errorf("invalid_sources")
	}
	inputs := make([]AssetInput, len(sources))
	var total int64
	for i, source := range sources {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("canceled")
		}
		if int64(len(source.Input.Data)) > MaxHelperBytes-total {
			return nil, fmt.Errorf("invalid_sources")
		}
		total += int64(len(source.Input.Data))
		if source.Classification != "nonsecret" {
			return nil, fmt.Errorf("source_identity_unverified")
		}
		if nativePlanCredentialMaterial([]string{source.Input.Path, string(source.Input.Data)}) {
			return nil, fmt.Errorf("source_identity_unverified")
		}
		inputs[i] = source.Input
	}
	bundle, files, _, err := describeAssetSource(ctx, inputs)
	if err != nil {
		return nil, fmt.Errorf("invalid_sources")
	}
	canonical, err := CanonicalLocalRef(ref)
	if err != nil || canonical != ref {
		return nil, fmt.Errorf("invalid_workflow_reference")
	}
	data, ok := files[ref]
	if !ok {
		return nil, fmt.Errorf("missing_workflow")
	}
	w, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("invalid_workflow")
	}
	jobs := make([]string, 0, len(w.Jobs))
	for id := range w.Jobs {
		jobs = append(jobs, id)
	}
	sort.Strings(jobs)
	validation := newNativePlanValidation(ctx)
	if err := validateWorkflow(w, validation.schemas, validation.step, validation.protocol, validation.references, jobs); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("canceled")
		}
		if errors.Is(err, errNativePlanMaterializationLimit) {
			return nil, errNativePlanMaterializationLimit
		}
		return nil, fmt.Errorf("invalid_workflow")
	}
	resolved, err := resolveInputs(w.On.WorkflowCall, selection.Inputs, nil)
	if err != nil {
		return nil, fmt.Errorf("unresolved_workflow_inputs")
	}
	if nativePlanCredentialMaterial(resolved) {
		return nil, fmt.Errorf("input_identity_unverified")
	}
	ownedSources := make([]NativePlanSource, len(sources))
	for i, source := range sources {
		ownedSources[i] = source
		ownedSources[i].Input.Data = files[source.Input.Path]
	}
	skills, err := capturedOwnedPlanSkills(ctx, w, resolved, ownedSources, selection)
	if err != nil {
		return nil, err
	}
	result := &NativePlan{Sources: bundle, skillProjections: newNativePlanSkillProjections()}
	materialization := newNativePlanMaterialization(ctx)
	materialization.validation = validation
	skillText, err := materialization.skillText.newContext(resolved)
	if err != nil {
		return nil, err
	}
	for _, id := range jobs {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("canceled")
		}
		job := w.Jobs[id]
		coordinate := ref + "/jobs/" + id
		if job.Uses != "" || job.ForEach != nil || job.Repeat != nil {
			result.Tasks = append(result.Tasks, NativePlanTask{Coordinate: coordinate, Reason: "unresolved_job_occurrence"})
			continue
		}
		var walk func([]Step, string, bool, string, string, any) error
		walk = func(steps []Step, prefix string, conditional bool, bindingReason, handler string, parentOutput any) error {
			for i, step := range steps {
				if ctx.Err() != nil {
					return fmt.Errorf("canceled")
				}
				position := fmt.Sprintf("%s/%d", prefix, i+1)
				reason := bindingReason
				if reason == "" {
					if containsExpression(reuseBindings(step)) {
						reason = "unresolved_reuse_bindings"
					} else if validateReuseBindings(step, expressionContext{}) != nil {
						reason = "invalid_reuse_bindings"
					}
				}
				if step.Conversation != nil {
					result.Tasks = append(result.Tasks, NativePlanTask{Coordinate: position, Reason: "unresolved_conversation"})
				}
				if handler != "" {
					if step.Uses == "agent/run" && step.With["input"] == nil {
						reason = "unresolved_lifecycle_controls"
					}
					step = nativePlanLifecycleStep(step, parentOutput, handler)
				}
				if step.Uses == "agent/run" {
					task := NativePlanTask{Reason: reason}
					if reason == "" {
						task = nativePlanTask(w, files, ref, step, resolved, materialization)
					}
					if task.Reason == "" && step.With["skill"] != nil {
						occurrenceSkills := skills
						var skillErr error
						if len(task.CatalogMembers) != 0 {
							occurrenceSkills, skillErr = nativePlanForwardedSkill(ctx, step, resolved, resolved, skills, result.skillProjections)
						}
						if skillErr == nil {
							task.SkillDefaultModel = task.Definition.Model == "" && step.With["model"] == nil
							task.Skill, skillErr = nativePlanSkill(ctx, w, step, task, occurrenceSkills, resolved, selection.Workspace, result.skillProjections, skillText)
						}
						if skillErr != nil {
							task.Reason = skillErr.Error()
						} else {
							task.SkillBinding = nativePlanSkillBindingID(task.Skill.Binding)
						}
					}
					task.Coordinate = position
					if conditional || step.If != "" {
						task.Reason = "unresolved_condition"
					}
					result.Tasks = append(result.Tasks, task)
				}
				for j, children := range [][]Step{step.Parallel, step.Sequence, step.OnResult, step.OnComplete, step.OnIncomplete, step.OnError, step.OnFailure, step.Finally} {
					kind := []string{"", "", "onResult", "onComplete", "onIncomplete", "onError", "onFailure", "finally"}[j]
					if err := walk(children, fmt.Sprintf("%s/children/%d", position, j+1), conditional || step.If != "", reason, kind, step.With["output"]); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if err := walk(job.Steps, coordinate+"/steps", job.If != "", "", "", nil); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("canceled")
	}
	return result, nil
}

func nativePlanTask(w *Workflow, files map[string][]byte, ref string, step Step, inputs map[string]any, materialization *nativePlanMaterialization) NativePlanTask {
	unresolved := func(reason string) NativePlanTask { return NativePlanTask{Reason: reason} }
	choices, err := agentDefinitionChoices(step.With["agent"])
	if err != nil {
		return unresolved("invalid_definition_selection")
	}
	var members []*AgentDefinition
	var definition *AgentDefinition
	var selected string
	name, _ := step.With["agent"].(string)
	if choices != nil {
		definitions := map[string]*AgentDefinition{}
		for _, alias := range nativePlanKeys(choices) {
			member, reason := nativePlanDefinition(files, ref, choices[alias], materialization)
			if reason != "" {
				return unresolved(reason)
			}
			members = append(members, member)
			definitions[alias] = member
		}
		value, err := renderNativePlanValue(step.With["agent"].(map[string]any)["select"], inputs)
		if err != nil {
			return unresolved("unresolved_catalog_selection")
		}
		selected, _ = value.(string)
		var ok bool
		definition, ok = selectedAgentDefinition(definitions, value)
		if !ok {
			return unresolved("unknown_catalog_selection")
		}
	}
	if strings.Contains(name, "${{") {
		return unresolved("unresolved_definition_selection")
	}
	// Inspect values in place: copying With would duplicate unbounded output data
	// before the request-wide output preflight. Agent and skill have input rules.
	for key, value := range step.With {
		if key != "agent" && key != "skill" && containsExpression(value) {
			return unresolved("unresolved_parameters")
		}
	}
	if definition == nil {
		var reason string
		definition, reason = nativePlanDefinition(files, ref, name, materialization)
		if reason != "" {
			return unresolved(reason)
		}
	}
	prompt, err := agentTaskMessage(step.With)
	if err != nil {
		return unresolved("invalid_prompt_controls")
	}
	if _, err := AgentTaskPrompt(prompt, step.With["input"]); err != nil {
		return unresolved("invalid_prompt_controls")
	}
	if strings.Contains(definition.Model, "${{") {
		return unresolved("unresolved_model")
	}
	outputWeight, reason := materialization.outputWeight(w, step.With["output"])
	if reason != "" {
		return unresolved(reason)
	}
	if err := materialization.validation.step(w, step); err != nil {
		return unresolved("invalid_output_contract")
	}
	if !materialization.validation.allowed(w, step) {
		return unresolved("output_materialization_limit")
	}
	// Spend work before parsing even if a later independent control rejects.
	materialization.outputRemaining -= outputWeight
	output, err := resolveNamedOutput(w, step.With["output"])
	if err != nil {
		return unresolved("invalid_output_contract")
	}
	if containsExpression(output) {
		return unresolved("unresolved_output_contract")
	}
	contract, err := ParseAgentOutputContract(output)
	if err != nil {
		return unresolved("invalid_output_contract")
	}
	if _, err := AgentTaskPrompt(agentTaskOutputPrompt(prompt, contract), step.With["input"]); err != nil {
		return unresolved("invalid_prompt_controls")
	}
	task := NativePlanTask{Definition: definition, Output: contract, CatalogSelection: selected, CatalogMembers: members}
	if value := step.With["model"]; value != nil {
		model, ok := value.(string)
		if !ok || strings.Contains(model, "${{") {
			return unresolved("unresolved_model")
		}
		task.Model = model
	}
	if containsExpression(step.With["workspace"]) || containsExpression(step.With["turns"]) || step.With["checklist"] != nil {
		return unresolved("unresolved_execution_controls")
	}
	task.Workspace, _ = step.With["workspace"].(string)
	task.Turns, err = agentTaskTurns(step.With["turns"])
	if err != nil {
		return unresolved("invalid_turn_controls")
	}
	return task
}

func nativePlanDefinition(files map[string][]byte, ref, name string, materialization *nativePlanMaterialization) (*AgentDefinition, string) {
	if path.IsAbs(name) || strings.ContainsAny(name, "\x00\\") {
		return nil, "invalid_definition_reference"
	}
	name = path.Join(path.Dir(ref), name)
	if _, err := assetPath(name); err != nil {
		return nil, "invalid_definition_reference"
	}
	if _, exists := files[name]; !exists {
		var choices []string
		for key := range files {
			if path.Dir(key) == name && isYAMLDefinition(key) {
				choices = append(choices, key)
			}
		}
		if len(choices) != 1 {
			return nil, "missing_definition"
		}
		name = choices[0]
	}
	if !isYAMLDefinition(name) {
		return nil, "invalid_definition_reference"
	}
	definition, err := materialization.definition(name, files[name])
	if err != nil {
		return nil, "invalid_definition"
	}
	if containsExpression(definition.Model) {
		return nil, "unresolved_model"
	}
	return definition, ""
}
