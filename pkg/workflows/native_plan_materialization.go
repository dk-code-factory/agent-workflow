package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp/syntax"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

// This state belongs to one inspection. Cached definitions contain only strings:
// ParseAgentDefinition cannot populate its yaml-excluded NativePolicy field.
// Each occurrence still owns its definition struct and mutable output contract.
type nativePlanMaterialization struct {
	ctx             context.Context
	validation      *nativePlanValidation
	inputValues     *nativePlanInputMaterialization
	skillText       *nativePlanSkillText
	definitions     map[string]*AgentDefinition
	namedWeights    map[nativePlanNamedWeightKey]int64
	outputRemaining int64
	interruption    error
}

type nativePlanNamedWeightKey struct {
	workflow *Workflow
	name     string
}

func newNativePlanMaterialization(ctx context.Context) *nativePlanMaterialization {
	return &nativePlanMaterialization{ctx: ctx, inputValues: newNativePlanInputMaterialization(ctx), skillText: newNativePlanSkillText(ctx), definitions: map[string]*AgentDefinition{}, namedWeights: map[nativePlanNamedWeightKey]int64{}, outputRemaining: MaxHelperBytes}
}

func (m *nativePlanMaterialization) definition(name string, data []byte) (*AgentDefinition, error) {
	if err := m.ctx.Err(); err != nil {
		m.interruption = err
		return nil, err
	}
	definition, cached := m.definitions[name]
	if !cached {
		var err error
		definition, err = ParseAgentDefinition(data)
		m.definitions[name] = definition
		if err != nil {
			return nil, err
		}
		definition.Source, definition.Bytes = name, string(data)
	}
	if definition == nil {
		return nil, fmt.Errorf("invalid definition")
	}
	copy := *definition
	return &copy, nil
}

func (m *nativePlanMaterialization) outputWeight(w *Workflow, raw any) (int64, string) {
	if raw == nil {
		return 0, ""
	}
	weight, err := nativePlanOutputWeightChecked(m.ctx, raw, MaxHelperBytes)
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			m.interruption = err
		}
		return 0, "output_materialization_limit"
	}
	if output, ok := raw.(map[string]any); ok {
		schema, named, err := namedOutputSchema(w, output)
		if err != nil {
			return 0, "invalid_output_contract"
		}
		if named {
			name := output["schema"].(string)
			cost, cached := m.namedWeights[nativePlanNamedWeightKey{w, name}]
			if !cached {
				if containsExpression(schema) {
					return 0, "unresolved_output_contract"
				}
				cost, err = nativePlanOutputWeightChecked(m.ctx, schema, MaxHelperBytes)
				if err != nil {
					if contextfailure.InterruptionOnly(err) {
						m.interruption = err
					}
					return 0, "output_materialization_limit"
				}
				m.namedWeights[nativePlanNamedWeightKey{w, name}] = cost
			}
			weight += cost
		}
	}
	// The contract, root maps and lazy pattern cache also have a fixed charge.
	weight += 256
	if weight > m.outputRemaining {
		return 0, "output_materialization_limit"
	}
	return weight, ""
}

// The 32 MiB allowance measures retained graph work, not process RSS: string
// bytes, 64 units per value, 64 per map key, plus conservative regexp work.
// It is checked and charged before schema normalization, including tasks later rejected.
func nativePlanOutputWeight(ctx context.Context, value any, available int64) (int64, bool) {
	weight, err := nativePlanOutputWeightChecked(ctx, value, available)
	return weight, err == nil
}

func nativePlanOutputWeightChecked(ctx context.Context, value any, available int64) (int64, error) {
	var interruption error
	var total int64
	add := func(n int64) bool {
		if n > available-total {
			return false
		}
		total += n
		return true
	}
	var walk func(any) bool
	walk = func(value any) bool {
		if err := ctx.Err(); err != nil {
			interruption = err
			return false
		}
		if !add(64) {
			return false
		}
		switch v := value.(type) {
		case string:
			return add(int64(len(v)))
		case json.Number:
			return add(int64(len(v)))
		case map[string]any:
			for key, child := range v {
				if !add(64+int64(len(key))) || !walk(child) {
					return false
				}
				if pattern, ok := child.(string); key == "pattern" && ok {
					cost, ok := nativePlanPatternWeight(pattern, available-total)
					if !ok || !add(cost) {
						return false
					}
				}
			}
		case []any:
			for _, child := range v {
				if !walk(child) {
					return false
				}
			}
		}
		return true
	}
	ok := walk(value)
	if interruption != nil {
		return total, interruption
	}
	if !ok {
		return total, errNativePlanMaterializationLimit
	}
	return total, nil
}

// Estimate repetition before regexp compilation can expand its instruction
// graph. Invalid patterns remain the production parser's responsibility.
func nativePlanPatternWeight(pattern string, available int64) (int64, bool) {
	if len(pattern) > maxAgentOutputPatternBytes {
		return 0, true
	}
	tree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return 0, true
	}
	var weight func(*syntax.Regexp) (int64, bool)
	weight = func(re *syntax.Regexp) (int64, bool) {
		cost := int64(256 + len(re.Rune)*256)
		for _, child := range re.Sub {
			n, ok := weight(child)
			if !ok || n > available-cost {
				return 0, false
			}
			cost += n
		}
		if re.Op == syntax.OpRepeat {
			copies := re.Max
			if copies < 0 {
				copies = re.Min + 1
			}
			if copies > 1 {
				if cost > available/int64(copies) {
					return 0, false
				}
				cost *= int64(copies)
			}
		}
		return cost, cost <= available
	}
	return weight(tree)
}

// A string occurrence diagnostic cannot carry an error cause. Keep the cause
// from its specific producer for the typed verification path.
func (m *nativePlanMaterialization) failure(reason string) error {
	if m.interruption != nil {
		return m.interruption
	}
	return fmt.Errorf("%s", reason)
}
