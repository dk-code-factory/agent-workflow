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

// Shared producer: only the default clone is supplied by the bounded inspector.
// Required names, unknown inputs, defaults and all type/secret checks stay here.
func resolveInputsWith(call *WorkflowCall, supplied map[string]any, secrets map[string]string, clone func(any) (any, error), check func() error) (map[string]any, error) {
	if check != nil {
		if err := check(); err != nil {
			return nil, err
		}
	}
	out := map[string]any{}
	for k, v := range supplied {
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
	for k := range supplied {
		if check != nil {
			if err := check(); err != nil {
				return nil, err
			}
		}
		if _, ok := call.Inputs[k]; !ok {
			return nil, fmt.Errorf("unknown input %q", k)
		}
	}
	for k, spec := range call.Inputs {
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
	for k, spec := range call.Secrets {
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
