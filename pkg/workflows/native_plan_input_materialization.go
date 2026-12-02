package workflows

import (
	"context"
	"fmt"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

var errNativePlanInputMaterializationLimit = fmt.Errorf("input_materialization_limit")

// One inspection shares a separate32MiB prospective construction/work allowance.
// Units are64 per visited/constructed value, declaration and container slot,
// authored and
// map-key/string bytes, and both the
// temporary fmt text and final interpolated bytes. Borrowed strings are counted
// as work too. This bounds repeated traversal/construction, not process RSS.
// No cache or mutable rendered graph is shared across invocations.
type nativePlanInputMaterialization struct {
	allowSecretRefs bool
	ctx             context.Context
	remaining       int64
}

func newNativePlanInputMaterialization(ctx context.Context) *nativePlanInputMaterialization {
	return &nativePlanInputMaterialization{ctx: ctx, remaining: MaxHelperBytes}
}
func (m *nativePlanInputMaterialization) check() error { return m.ctx.Err() }
func nativePlanInputCheck(m *nativePlanInputMaterialization) func() error {
	if m == nil {
		return nil
	}
	return m.check
}
func (m *nativePlanInputMaterialization) take(n int64) error {
	if err := m.check(); err != nil {
		return err
	}
	if n < 0 || n > m.remaining {
		m.remaining = 0
		return errNativePlanInputMaterializationLimit
	}
	m.remaining -= n
	return nil
}
func (m *nativePlanInputMaterialization) container(count int) error {
	if err := m.take(64); err != nil {
		return err
	}
	if int64(count) > m.remaining/64 {
		m.remaining = 0
		return errNativePlanInputMaterializationLimit
	}
	return m.take(int64(count) * 64)
}

// Called by the actual renderer BEFORE make(map/slice); strings are charged
// after the actual expression evaluator has established their construction.
func (m *nativePlanInputMaterialization) value(value any) error {
	if err := m.check(); err != nil {
		return err
	}
	switch v := value.(type) {
	case string:
		return nil
	case map[string]any:
		if err := m.container(len(v)); err != nil {
			return err
		}
		for key, err := range constructionKeys(v, m.check) {
			if err != nil {
				return err
			}
			if err := m.take(int64(len(key))); err != nil {
				return err
			}
		}
		return nil
	case []any:
		return m.container(len(v))
	default:
		return m.take(64)
	}
}

// Complete prospective traversal precedes ANY deep clone. Traversal checks
// cancellation and spends allowance itself, including unsuccessful attempts.
func (m *nativePlanInputMaterialization) cloneWeight(value any) error {
	if err := m.value(value); err != nil {
		return err
	}
	switch v := value.(type) {
	case string:
		return m.take(64 + int64(len(v)))
	case map[string]any:
		for key, err := range constructionKeys(v, m.check) {
			if err != nil {
				return err
			}
			if err := m.cloneWeight(v[key]); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := m.cloneWeight(item); err != nil {
				return err
			}
		}
	}
	return nil
}
func (m *nativePlanInputMaterialization) clone(value any) (any, error) {
	if err := m.cloneWeight(value); err != nil {
		return nil, err
	}
	// The same production clone also checks while allocating/copying, so a
	// cancellation after the preflight cannot run the whole reserved traversal.
	return cloneJSONValueChecked(value, m.check)
}
func (m *nativePlanInputMaterialization) resolveInputs(call *WorkflowCall, supplied map[string]any) (map[string]any, error) {
	// resolveInputs makes one shallow result map, then deep-copies missing
	// defaults. Reserve all result slots/keys before entering that actual producer.
	count := len(supplied)
	// Absent optional declarations still cause real producer work on every call.
	if call != nil {
		for key, spec := range call.Inputs {
			if err := m.take(64); err != nil {
				return nil, err
			}
			if _, ok := supplied[key]; !ok && spec.Default != nil {
				count++
			}
		}
		for range call.Secrets {
			if err := m.take(64); err != nil {
				return nil, err
			}
		}
	}
	if err := m.container(count); err != nil {
		return nil, err
	}
	for key, err := range constructionKeys(supplied, m.check) {
		if err != nil {
			return nil, err
		}
		if err := m.take(int64(len(key))); err != nil {
			return nil, err
		}
	}
	if call != nil {
		for key, err := range constructionKeys(call.Inputs, m.check) {
			if err != nil {
				return nil, err
			}
			spec := call.Inputs[key]
			if err := m.check(); err != nil {
				return nil, err
			}
			if _, ok := supplied[key]; !ok && spec.Default != nil {
				if err := m.take(int64(len(key))); err != nil {
					return nil, err
				}
			}
		}
	}
	if m.allowSecretRefs && call != nil {
		copy := *call
		copy.Secrets = nil
		call = &copy
	}
	return resolveInputsWith(call, supplied, nil, m.clone, m.check)
}

// Root reporting uses the same fixed error mapping as the public inspector.
func (m *nativePlanInputMaterialization) resolveRootInputs(call *WorkflowCall, supplied map[string]any) (map[string]any, error) {
	resolved, err := m.resolveInputs(call, supplied)
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return nil, err
		}
		if err == errNativePlanInputMaterializationLimit {
			return nil, err
		}
		return nil, fmt.Errorf("unresolved_workflow_inputs")
	}
	return resolved, nil
}

func (m *nativePlanInputMaterialization) interpolation(input string, matches [][]string, ec expressionContext) error {
	literal := int64(len(input))
	var formatted int64
	for _, match := range matches {
		if err := m.check(); err != nil {
			return err
		}
		literal -= int64(len(match[0]))
		value, err := evalExpression(match[1], ec)
		if err != nil {
			return err
		}
		// Use the existing exact plain-JSON fmt representation counter. Visits
		// account/cancel even zero-byte leaves without invoking fmt or user methods.
		remaining := int(m.remaining)
		before := remaining
		var visits int64
		fits, plain := skillTextValueFitsChecked(value, &remaining, func() bool {
			if m.check() != nil {
				return false
			}
			if remaining < 64 {
				return false
			}
			remaining -= 64
			visits += 64
			return true
		}, m.check)
		if err := m.check(); err != nil {
			return err
		}
		if !fits || !plain {
			m.remaining = 0
			return errNativePlanInputMaterializationLimit
		}
		formatted += int64(before-remaining) - visits
		m.remaining = int64(remaining)
	}
	// The first charge covered temporary fmt strings and visiting their source;
	// reserve the complete final replacement BEFORE ReplaceAllStringFunc runs.
	return m.take(64 + literal + formatted)
}
