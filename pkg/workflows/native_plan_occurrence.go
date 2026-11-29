package workflows

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

func nativePlanKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func renderNativePlanValue(value any, inputs map[string]any) (any, error) {
	var check func(any) bool
	check = func(value any) bool {
		switch value := value.(type) {
		case string:
			for _, expression := range skillInputExpression.FindAllString(value, -1) {
				name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expression, "${{"), "}}"))
				name = strings.Split(strings.TrimPrefix(name, "inputs."), ".")[0]
				if _, ok := inputs[name]; !ok {
					return false
				}
			}
			return !strings.Contains(skillInputExpression.ReplaceAllString(value, ""), "${{")
		case map[string]any:
			for _, item := range value {
				if !check(item) {
					return false
				}
			}
		case []any:
			for _, item := range value {
				if !check(item) {
					return false
				}
			}
		}
		return true
	}
	if !check(value) {
		return nil, fmt.Errorf("unresolved_occurrence_inputs")
	}
	rendered, err := renderValue(value, expressionContext{Inputs: inputs})
	if err != nil || containsExpression(rendered) {
		return nil, fmt.Errorf("unresolved_occurrence_inputs")
	}
	return rendered, nil
}

func nativePlanForwardedSkill(ctx context.Context, step Step, inputs, entryInputs map[string]any, entrySkills map[string]*SkillSource, projections *nativePlanSkillProjections) (map[string]*SkillSource, error) {
	selection, err := parseSkillSelection(step.With["skill"])
	if err != nil || selection == nil {
		return nil, fmt.Errorf("invalid_skill_selection")
	}
	byIdentity := map[string]*SkillSource{}
	bindings := map[string]*SkillBinding{}
	for _, name := range nativePlanKeys(entrySkills) {
		source := entrySkills[name]
		binding, err := projections.binding(ctx, source, selection)
		if errors.Is(err, errSkillResourceUnavailable) { continue }
		if err != nil { return nil, fmt.Errorf("invalid_skill_resources") }
		if err := admitSkillInputBinding(bindings, entryInputs[name], binding); err != nil {
			return nil, fmt.Errorf("ambiguous_skill_input")
		}
		byIdentity[actionHash(binding)] = source
	}
	binding := selectedSkillInputBinding(bindings, inputs[selection.Input])
	source := byIdentity[actionHash(binding)]
	if source == nil {
		return nil, fmt.Errorf("unadmitted_skill_input")
	}
	return map[string]*SkillSource{selection.Input: source}, nil
}
