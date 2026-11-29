package workflows

import (
	"context"
	"fmt"
	"path"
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
// content is nonsecret before exposing its exact source digests. Static calls
// and supplied-input catalog choices are resolved without runtime state.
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
	validation := newNativePlanValidation(ctx)
	closure, err := nativePlanClosure(ctx, files, ref, validation)
	if err != nil {
		return nil, err
	}
	w := closure[ref]
	materialization := newNativePlanMaterialization(ctx)
	resolved, err := materialization.inputValues.resolveInputs(w.On.WorkflowCall, selection.Inputs)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("canceled")
		}
		if err == errNativePlanInputMaterializationLimit {
			return nil, err
		}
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
	materialization.validation = validation
	return nativePlanOccurrences(ctx, closure, files, ref, resolved, skills, selection.Workspace, bundle, materialization)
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
		value, err := renderNativePlanValue(step.With["agent"].(map[string]any)["select"], inputs, materialization.inputValues)
		if err != nil {
			if err == errNativePlanInputMaterializationLimit {
				return unresolved(err.Error())
			}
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
