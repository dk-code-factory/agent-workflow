package workflows

import (
	"context"
	"path"
	"strings"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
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
	Pending           bool
	ControlsDigest    string
}

// NativePlan is a bounded description of supplied bytes. It has no runtime,
// store, resolver or callback and cannot grant execution authority.
type NativePlan struct {
	Boundaries       []NativePlanBoundary
	Sources          *AssetBundle
	Tasks            []NativePlanTask
	skillProjections *nativePlanSkillProjections
	calls            []nativePlanInvocation
}

// Private occurrence coordinates share the bounded inspection traversal. Raw
// inputs are snapshot identity; resolved inputs are only expression context.
type nativePlanInvocation struct {
	parent   int
	job, ref string
	inputs   map[string]any
}

// InspectNativePlan only reads supplied memory. Callers must establish that
// content is nonsecret before exposing its exact source digests. Static calls
// and supplied-input catalog choices are resolved without runtime state.
// Output contracts share a request-wide materialization allowance; over-limit
// occurrences remain present with the fixed output_materialization_limit reason.
func InspectNativePlan(ctx context.Context, sources []NativePlanSource, ref string, options ...NativePlanSelection) (*NativePlan, error) {
	capture, err := CaptureNativePlan(ctx, sources, options...)
	if err != nil {
		return nil, err
	}
	return capture.Inspect(ctx, ref)
}

func nativePlanTask(w *Workflow, files map[string][]byte, ref string, step Step, inputs map[string]any, materialization *nativePlanMaterialization) NativePlanTask {
	return nativePlanTaskMode(w, files, ref, step, inputs, materialization, false)
}

// Controls-only inspection deliberately does not validate a task message or
// payload. The ordinary task path retains its complete admission semantics.
func nativePlanTaskMode(w *Workflow, files map[string][]byte, ref string, step Step, inputs map[string]any, materialization *nativePlanMaterialization, controlsOnly bool) NativePlanTask {
	unresolved := func(reason string) NativePlanTask { return NativePlanTask{Reason: reason} }
	// Task diagnostics are strings, but only the actual failing producer may
	// establish interruption. In particular validation owns a separate context
	// materialization record from the occurrence construction record.
	failed := func(reason string, err error) NativePlanTask {
		if contextfailure.InterruptionOnly(err) {
			materialization.interruption = err
		}
		return unresolved(reason)
	}
	// Unsupported orchestration controls are independent of supported values
	// that may require runtime results. A pending model cannot admit a checklist.
	if hasChecklist(step) {
		return unresolved("unresolved_execution_controls")
	}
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
			if contextfailure.InterruptionOnly(err) {
				return failed("unresolved_catalog_selection", err)
			}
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
	// Resolve supported controls with the same bounded production renderer used
	// by reusable inputs. Definition/skill selection have their own admission
	// rules; output contracts remain static and independently budgeted.
	rendered := make(map[string]any, len(step.With))
	pending := false
	pendingKeys := map[string]bool{}
	for _, key := range nativePlanKeys(step.With) {
		value := step.With[key]
		if controlsOnly && (key == "prompt" || key == "message" || key == "input") {
			continue
		}
		if key == "agent" || key == "skill" || key == "output" {
			rendered[key] = value
			continue
		}
		if containsExpression(value) {
			value, err = renderNativePlanValue(value, inputs, materialization.inputValues)
			if err != nil {
				if contextfailure.InterruptionOnly(err) {
					return failed("unresolved_parameters", err)
				}
				if err == errNativePlanInputMaterializationLimit {
					return unresolved(err.Error())
				}
				// An unknown runtime value cannot hide unsafe or over-budget
				// sibling construction. Keep charging this request's shared
				// allowance in stable key order before returning pending evidence.
				pending = true
				pendingKeys[key] = true
				continue
			}
			if nativePlanCredentialMaterial(value) {
				return unresolved("input_identity_unverified")
			}
		}
		rendered[key] = value
	}
	step.With = rendered
	if definition == nil {
		var reason string
		definition, reason = nativePlanDefinition(files, ref, name, materialization)
		if reason != "" {
			return unresolved(reason)
		}
	}
	var prompt string
	if !controlsOnly {
		prompt, err = agentTaskMessage(step.With)
		if err != nil && !pendingKeys["prompt"] && !pendingKeys["message"] {
			return unresolved("invalid_prompt_controls")
		}
		if _, err := AgentTaskPrompt(prompt, step.With["input"]); err != nil {
			return unresolved("invalid_prompt_controls")
		}
	}
	if strings.Contains(definition.Model, "${{") {
		return unresolved("unresolved_model")
	}
	outputWeight, reason := materialization.outputWeight(w, step.With["output"])
	if reason != "" {
		return unresolved(reason)
	}
	if err := materialization.validation.step(w, step); err != nil {
		return failed("invalid_output_contract", err)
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
	if !controlsOnly {
		if _, err := AgentTaskPrompt(agentTaskOutputPrompt(prompt, contract), step.With["input"]); err != nil {
			return unresolved("invalid_prompt_controls")
		}
	}
	task := NativePlanTask{Definition: definition, Output: contract, CatalogSelection: selected, CatalogMembers: members, ControlsDigest: actionHash(rendered)}
	if value := step.With["model"]; value != nil {
		model, ok := value.(string)
		if !ok || strings.Contains(model, "${{") {
			return unresolved("unresolved_model")
		}
		task.Model = model
	}
	if containsExpression(step.With["workspace"]) || containsExpression(step.With["turns"]) {
		return unresolved("unresolved_execution_controls")
	}
	task.Workspace, _ = step.With["workspace"].(string)
	task.Turns, err = agentTaskTurns(step.With["turns"])
	if err != nil {
		return unresolved("invalid_turn_controls")
	}
	// Unknown supported values grant only pending evidence after every known
	// sibling has passed its ordinary semantic validation and shared budgets.
	if pending {
		return NativePlanTask{Reason: "unresolved_parameters", Pending: true}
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
