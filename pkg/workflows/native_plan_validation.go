package workflows

import (
	"context"
	"encoding/json"
	"fmt"
)

var errNativePlanMaterializationLimit = fmt.Errorf("output_materialization_limit")

// Validation has its own bounded temporary work allowance, separate from the
// retained occurrence allowance. Identical authored outputs are validated once;
// this cache holds only bounded keys, not mutable contracts or compiled regexps.
// Outputs skipped by this pass can never produce an admitted occurrence.
type nativePlanValidation struct {
	materialization *nativePlanMaterialization
	accepted        map[nativePlanScopedOutputKey]bool
	keyRemaining    int64
	remaining       int64
}

// A named output belongs to its parsed callee, not merely its authored name.
// Call inputs cannot change an admitted output: dynamic outputs stay unresolved.
// One request-wide allowance still accounts for every callee and cache key.
type nativePlanScopedOutputKey struct {
	workflow *Workflow
	output   string
}

func newNativePlanValidation(ctx context.Context) *nativePlanValidation {
	return &nativePlanValidation{materialization: newNativePlanMaterialization(ctx), accepted: map[nativePlanScopedOutputKey]bool{}, keyRemaining: MaxHelperBytes, remaining: MaxHelperBytes}
}

func (v *nativePlanValidation) schemas(w *Workflow) error {
	return validateNamedSchemasWith(w, func(schema map[string]any) error {
		cost, err := nativePlanOutputWeightChecked(v.materialization.ctx, schema, v.remaining)
		if err != nil {
			return err
		}
		v.remaining -= cost
		return nil
	})
}

func nativePlanOutputValidationKey(step Step) (string, error) {
	key, err := json.Marshal(step.With["output"])
	if completionAware(step) && step.Uses == "agent/run" {
		return "completion:" + string(key), err
	}
	return string(key), err
}

func (v *nativePlanValidation) step(w *Workflow, step Step) error {
	if err := v.materialization.ctx.Err(); err != nil {
		return err
	}
	// Check the full source graph before serializing cache keys or resolving
	// named schemas. Repeated cache hits still perform cancellation checks.
	cost, reason := v.materialization.outputWeight(w, step.With["output"])
	if reason == "invalid_output_contract" {
		return fmt.Errorf("invalid output contract")
	}
	if reason != "" {
		if v.materialization.interruption != nil {
			return v.materialization.interruption
		}
		if step.Uses != "agent/run" {
			return errNativePlanMaterializationLimit
		}
		return nil
	}
	key, err := nativePlanOutputValidationKey(step)
	if err != nil {
		return err
	}
	if v.accepted[nativePlanScopedOutputKey{w, key}] {
		return nil
	}
	// Completion validation parses the contract before the ordinary output
	// parser, so both passes must be covered before either can run.
	if completionAware(step) && step.Uses == "agent/run" {
		cost *= 2
	}
	keyCost := int64(len(key))
	if step.With["output"] == nil {
		keyCost = 0
	}
	if cost > v.remaining || keyCost > v.keyRemaining {
		if step.Uses != "agent/run" {
			return errNativePlanMaterializationLimit
		}
		return nil
	}
	if err := validateStepOutput(w, step); err != nil {
		return err
	}
	v.remaining -= cost
	v.keyRemaining -= keyCost
	v.accepted[nativePlanScopedOutputKey{w, key}] = true
	return nil
}

func (v *nativePlanValidation) allowed(w *Workflow, step Step) bool {
	key, err := nativePlanOutputValidationKey(step)
	return err == nil && v.accepted[nativePlanScopedOutputKey{w, key}]
}

// Borrow author data until the normal occurrence preflight. This avoids copying
// an inherited inline schema before the same production default rule is checked.
func nativePlanLifecycleStep(step Step, parentOutput any, kind string) Step {
	with := make(map[string]any, len(step.With)+2)
	for key, value := range step.With {
		with[key] = value
	}
	input, output := lifecycleStepDefaultControls(step, parentOutput, kind)
	if input != nil {
		with["input"] = input
	}
	if output != nil {
		with["output"] = output
	}
	step.With = with
	return step
}

// Result-reference checking only reads graphs. Borrow the selected schema so
// repeated references do not normalize another private copy before admission.
func (v *nativePlanValidation) references(w *Workflow) error {
	return validateResultReferencesWith(w, func(w *Workflow, raw any) (any, error) {
		if err := v.materialization.ctx.Err(); err != nil {
			return nil, err
		}
		output, ok := raw.(map[string]any)
		if !ok {
			return raw, nil
		}
		schema, named, err := namedOutputSchema(w, output)
		if err != nil {
			return nil, err
		}
		if !named {
			return raw, nil
		}
		resolved := make(map[string]any, len(output))
		for key, value := range output {
			resolved[key] = value
		}
		resolved["schema"] = schema
		return resolved, nil
	})
}

func (v *nativePlanValidation) protocol(w *Workflow, job string, step Step) error {
	return validateContainerProtocolWith(w, job, step, func(w *Workflow, raw any) error {
		if err := v.materialization.ctx.Err(); err != nil {
			return err
		}
		output := map[string]any{"format": "json", "schema": raw}
		cost, reason := v.materialization.outputWeight(w, output)
		if reason != "" {
			if v.materialization.interruption != nil {
				return v.materialization.interruption
			}
			return errNativePlanMaterializationLimit
		}
		// This parser differs from agent output parsing, so use a distinct key.
		encoded, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		key := "container:" + string(encoded)
		if v.accepted[nativePlanScopedOutputKey{w, key}] {
			return nil
		}
		if cost > v.remaining || int64(len(key)) > v.keyRemaining {
			return errNativePlanMaterializationLimit
		}
		if _, _, err := resolveContainerSchema(w, raw); err != nil {
			return err
		}
		v.remaining -= cost
		v.keyRemaining -= int64(len(key))
		v.accepted[nativePlanScopedOutputKey{w, key}] = true
		return nil
	})
}
