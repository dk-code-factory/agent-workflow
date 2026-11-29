package workflows

import (
	"encoding/json"
	"fmt"
	"io"
)

func readDefinition(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, (4<<20)+1))
	if err == nil && len(b) > 4<<20 {
		err = fmt.Errorf("workflow exceeds 4 MiB")
	}
	return b, err
}

func resolveInputs(call *WorkflowCall, supplied map[string]any, secrets map[string]string) (map[string]any, error) {
	return resolveInputsWith(call, supplied, secrets, func(value any) (any, error) { return cloneJSONValue(value), nil }, nil)
}

// Shared producer: bounded inspection supplies default cloning and key ordering.
// Required names, unknown inputs, defaults and all type/secret checks stay here.
func resolveInputsWith(call *WorkflowCall, supplied map[string]any, secrets map[string]string, clone func(any) (any, error), check func() error) (map[string]any, error) {
	if check != nil {
		if err := check(); err != nil {
			return nil, err
		}
	}
	out := map[string]any{}
	for k, err := range constructionKeys(supplied, check) {
		if err != nil {
			return nil, err
		}
		v := supplied[k]
		if check != nil {
			if err := check(); err != nil {
				return nil, err
			}
		}
		out[k] = v
	}
	if call == nil {
		return out, nil
	}
	for k, err := range constructionKeys(supplied, check) {
		if err != nil {
			return nil, err
		}
		if check != nil {
			if err := check(); err != nil {
				return nil, err
			}
		}
		if _, ok := call.Inputs[k]; !ok {
			return nil, fmt.Errorf("unknown input %q", k)
		}
	}
	for k, err := range constructionKeys(call.Inputs, check) {
		if err != nil {
			return nil, err
		}
		spec := call.Inputs[k]
		if check != nil {
			if err := check(); err != nil {
				return nil, err
			}
		}
		value, ok := out[k]
		if !ok && spec.Default != nil {
			var err error
			value, err = clone(spec.Default)
			if err != nil {
				return nil, err
			}
			out[k] = value
			ok = true
		}
		if !ok {
			if spec.Required {
				return nil, fmt.Errorf("required input %q is missing", k)
			}
			continue
		}
		valid := true
		switch spec.Type {
		case "string", "":
			_, valid = value.(string)
		case "boolean":
			_, valid = value.(bool)
		case "number":
			if number, ok := value.(json.Number); ok {
				_, valid = asNumericDecimal(number)
			} else {
				_, valid = asNumericFloat(value)
			}
		case "object", "skill":
			_, valid = value.(map[string]any)
		case "array":
			_, valid = value.([]any)
		}
		if !valid {
			return nil, fmt.Errorf("input %q must have type %s", k, spec.Type)
		}
	}
	for k, err := range constructionKeys(call.Secrets, check) {
		if err != nil {
			return nil, err
		}
		spec := call.Secrets[k]
		if check != nil {
			if err := check(); err != nil {
				return nil, err
			}
		}
		if spec.Required && secrets[k] == "" {
			return nil, fmt.Errorf("required secret %q is missing", k)
		}
	}
	return out, nil
}

// Bounded construction visits maps lexically, so early errors cannot change
// shared work spent by later occurrences. Callers reserve slots/declarations
// before requesting keys; two string-key scratch arrays fit that reservation.
// Ordinary nil-check callers retain direct map traversal without key scratch.
func constructionKeys[T any](values map[string]T, check func() error) func(func(string, error) bool) {
	return func(yield func(string, error) bool) {
		if check == nil {
			for key := range values {
				if !yield(key, nil) {
					return
				}
			}
			return
		}
		if err := check(); err != nil {
			yield("", err)
			return
		}
		keys := make([]string, 0, len(values))
		for key := range values {
			if err := check(); err != nil {
				yield("", err)
				return
			}
			keys = append(keys, key)
		}
		if err := check(); err != nil {
			yield("", err)
			return
		}
		scratch := make([]string, len(keys))
		// Bottom-up merge sorting checks cancellation while ordering, as well
		// as while collecting/yielding. No recursive or uncancellable sort.
		for width := 1; width < len(keys); width *= 2 {
			for start := 0; start < len(keys); start += 2 * width {
				middle, end := min(start+width, len(keys)), min(start+2*width, len(keys))
				left, right := start, middle
				for out := start; out < end; out++ {
					if err := check(); err != nil {
						yield("", err)
						return
					}
					if left < middle && (right == end || keys[left] <= keys[right]) {
						scratch[out] = keys[left]
						left++
					} else {
						scratch[out] = keys[right]
						right++
					}
				}
			}
			keys, scratch = scratch, keys
		}
		for _, key := range keys {
			if err := check(); err != nil {
				yield("", err)
				return
			}
			if !yield(key, nil) {
				return
			}
		}
	}
}
