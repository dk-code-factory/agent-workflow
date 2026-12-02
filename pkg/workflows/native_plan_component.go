package workflows

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// NativeComponentSelection describes controls of one captured direct native
// step. It is not a workflow invocation, task payload or execution binding.
type NativeComponentSelection struct {
	Workflow       string
	Job            string
	Step           int
	Classification string
	Inputs         map[string]any
	Skills         []NativePlanSkill
}

// OwnNativeComponentInputs classifies, bounds and copies plain JSON inputs
// before any caller can encode or resolve them. In particular it rejects Go
// objects with executable MarshalJSON methods without calling those methods.
func OwnNativeComponentInputs(classification string, inputs map[string]any) (map[string]any, error) {
	owned, err := nativePlanSelection([]NativePlanSelection{{Classification: classification, Inputs: inputs}})
	if err != nil {
		return nil, fmt.Errorf("input_identity_unverified")
	}
	return owned.Inputs, nil
}

// ResolveNativeComponentInputs resolves partial controls with the production
// declaration/default/type resolver over captured workflow bytes. This supplies
// skill-source discovery with the same defaults as component inspection; it is
// not task-payload validation or workflow admission.
func ResolveNativeComponentInputs(ctx context.Context, workflow []byte, classification string, supplied map[string]any) (map[string]any, error) {
	owned, err := OwnNativeComponentInputs(classification, supplied)
	if err != nil {
		return nil, err
	}
	w, err := Parse(workflow)
	if err != nil {
		return nil, fmt.Errorf("invalid_component_workflow")
	}
	return resolveNativeComponentInputs(newNativePlanInputMaterialization(ctx), w.On.WorkflowCall, owned)
}

func resolveNativeComponentInputs(m *nativePlanInputMaterialization, declaration *WorkflowCall, supplied map[string]any) (map[string]any, error) {
	// Required execution-only inputs may be absent; referenced control values
	// still have to resolve later. Preserve explicit null versus absent values.
	var call *WorkflowCall
	if declaration != nil {
		copy := *declaration
		copy.Inputs = make(map[string]Input, len(copy.Inputs))
		for name, spec := range declaration.Inputs {
			spec.Required = false
			copy.Inputs[name] = spec
		}
		copy.Secrets = nil
		call = &copy
	}
	resolved, err := m.resolveRootInputs(call, supplied)
	if err != nil {
		return nil, err
	}
	if nativePlanCredentialMaterial(resolved) {
		return nil, fmt.Errorf("input_identity_unverified")
	}
	return resolved, nil
}

// InspectComponentControls keeps the original package envelope intact while
// examining a component already reachable from its captured entry. Missing
// execution-only required inputs are permitted; no task-message validation or
// readiness claim is made. Only this separate API resolves input-only guards.
func (c *NativePlanCapture) InspectComponentControls(ctx context.Context, entry string, selected NativeComponentSelection) (*NativePlan, error) {
	if c == nil || selected.Step < 1 || !idPattern.MatchString(selected.Job) {
		return nil, fmt.Errorf("invalid_component_selection")
	}
	ref, err := CanonicalLocalRef(selected.Workflow)
	if err != nil || ref != selected.Workflow {
		return nil, fmt.Errorf("invalid_component_selection")
	}
	owned, err := nativePlanSelection([]NativePlanSelection{{Classification: selected.Classification, Inputs: selected.Inputs, Skills: selected.Skills, Workspace: c.selection.Workspace}})
	if err != nil {
		// The configured inspector may already have captured configuration.
		// Do not expose input hashes for any unclassified/invalid input graph.
		return nil, fmt.Errorf("input_identity_unverified")
	}
	m := newNativePlanMaterialization(ctx)
	validation := newNativePlanValidation(ctx)
	all, err := nativePlanClosure(ctx, c.files, entry, validation)
	if err != nil {
		return nil, err
	}
	if err := c.validateEnvelope(ctx, entry, all); err != nil {
		return nil, err
	}
	w := all[ref]
	if w == nil {
		return nil, fmt.Errorf("foreign_component")
	}
	job, ok := w.Jobs[selected.Job]
	if !ok || job.Uses != "" || selected.Step > len(job.Steps) {
		return nil, fmt.Errorf("invalid_component_coordinate")
	}
	step := job.Steps[selected.Step-1]
	if step.Uses != "agent/run" || step.Reuse != nil || len(step.Conversation) != 0 || len(step.Sequence) != 0 || len(step.Parallel) != 0 {
		return nil, fmt.Errorf("unsupported_component_shape")
	}
	coordinate := fmt.Sprintf("%s/jobs/%s/steps/%d", ref, selected.Job, selected.Step)
	result := &NativePlan{Sources: c.SourceManifest(), skillProjections: newNativePlanSkillProjections()}
	hold := func(reason string, pending bool) (*NativePlan, error) {
		result.Tasks = []NativePlanTask{{Coordinate: coordinate, Reason: reason, Pending: pending}}
		return result, nil
	}
	if job.ForEach != nil || job.Repeat != nil || job.Container != nil {
		return hold("unsupported_component_shape", false)
	}
	inputs, err := resolveNativeComponentInputs(m.inputValues, w.On.WorkflowCall, owned.Inputs)
	if err != nil {
		return nil, err
	}
	for _, guard := range []string{job.If, step.If} {
		if strings.TrimSpace(guard) == "" {
			continue
		}
		if err := componentKnownExpression(ctx, guard, inputs); err != nil {
			return hold("unresolved_component_guard", true)
		}
		allowed, err := evalIf(guard, expressionContext{Inputs: inputs})
		if err != nil {
			return hold("unresolved_component_guard", true)
		}
		if !allowed {
			return hold("component_inactive", false)
		}
	}
	// Check every referenced control path before the production renderer, whose
	// ordinary missing-object lookup may return nil. Prompt/message/input are
	// deliberately excluded; applications must bind those task semantics.
	for key, value := range step.With {
		if key == "prompt" || key == "message" || key == "input" {
			continue
		}
		if err := componentKnownValue(ctx, value, inputs); err != nil {
			return hold("unresolved_component_controls", true)
		}
	}
	m.validation = validation
	task := nativePlanTaskMode(w, c.files, ref, step, inputs, m, true)
	if m.interruption != nil {
		return nil, m.interruption
	}
	task.Coordinate = coordinate
	if task.Reason == "" && step.With["skill"] != nil {
		sources, err := capturedOwnedPlanSkills(ctx, w, inputs, c.sources, owned)
		if err != nil {
			return hold("unadmitted_component_skill", false)
		}
		text, err := m.skillText.newContext(inputs)
		if err != nil {
			return nil, err
		}
		task.SkillDefaultModel = task.Definition.Model == "" && step.With["model"] == nil
		task.Skill, err = nativePlanSkill(ctx, w, step, task, sources, inputs, c.selection.Workspace, result.skillProjections, text)
		if err != nil {
			return hold("unadmitted_component_skill", false)
		}
		task.SkillBinding = nativePlanSkillBindingID(task.Skill.Binding)
	}
	result.Tasks = []NativePlanTask{task}
	return result, nil
}

func componentKnownValue(ctx context.Context, value any, inputs map[string]any) error {
	budget := 4096
	var visit func(any, int) error
	visit = func(v any, depth int) error {
		budget--
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if depth > 64 || budget < 0 {
			return fmt.Errorf("component_expression_limit")
		}
		switch v := v.(type) {
		case string:
			for _, match := range expressionPattern.FindAllStringSubmatch(v, -1) {
				if err := componentKnownExpression(ctx, match[1], inputs); err != nil {
					return err
				}
			}
		case map[string]any:
			for _, item := range v {
				if err := visit(item, depth+1); err != nil {
					return err
				}
			}
		case []any:
			for _, item := range v {
				if err := visit(item, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return visit(value, 0)
}

// Validate the same operand grammar before evalIf, without evaluating unknown
// contexts or changing production truth/comparison semantics. Bounds precede
// recursive evaluation; quoted operands stay literals, including context names.
func componentKnownExpression(ctx context.Context, expression string, inputs map[string]any) error {
	expression = strings.TrimSpace(expression)
	if strings.HasPrefix(expression, "${{") && strings.HasSuffix(expression, "}}") {
		expression = strings.TrimSpace(expression[3 : len(expression)-2])
	}
	if len(expression) > 32<<10 {
		return fmt.Errorf("component_expression_limit")
	}
	budget := 512
	var check func(string, int) error
	check = func(expr string, depth int) error {
		budget--
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if depth > 64 || budget < 0 {
			return fmt.Errorf("component_expression_limit")
		}
		expr = strings.TrimSpace(expr)
		for _, operator := range []string{" or ", " and "} {
			if terms, ok := splitExpressionLogical(expr, operator); ok {
				for _, term := range terms {
					if err := check(term, depth+1); err != nil {
						return err
					}
				}
				return nil
			}
		}
		for _, operator := range []string{" == ", " != ", " >= ", " <= ", " > ", " < "} {
			if at := strings.Index(expr, operator); at >= 0 {
				if err := check(expr[:at], depth+1); err != nil {
					return err
				}
				return check(expr[at+len(operator):], depth+1)
			}
		}
		if strings.HasPrefix(expr, "not ") {
			return check(strings.TrimPrefix(expr, "not "), depth+1)
		}
		if len(expr) >= 2 && ((expr[0] == '\'' && expr[len(expr)-1] == '\'') || (expr[0] == '"' && expr[len(expr)-1] == '"')) {
			return nil
		}
		if expr == "true" || expr == "false" || expr == "null" {
			return nil
		}
		if _, err := strconv.ParseFloat(expr, 64); err == nil {
			return nil
		}
		parts := strings.Split(expr, ".")
		if len(parts) < 2 || parts[0] != "inputs" {
			return fmt.Errorf("unavailable_component_context")
		}
		var value any = inputs
		for _, part := range parts[1:] {
			object, ok := value.(map[string]any)
			if !ok || part == "" {
				return fmt.Errorf("unavailable_component_input")
			}
			value, ok = object[part]
			if !ok {
				return fmt.Errorf("unavailable_component_input")
			}
		}
		return nil
	}
	return check(expression, 0)
}
