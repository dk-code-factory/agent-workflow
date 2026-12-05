package workflows

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
)

// Names belong to one definition, including for reusable workflows. Expansion
// leaves the authoring model untouched and retains all contract repair options.
func resolveNamedOutput(w *Workflow, raw any) (any, error) {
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
	name := output["schema"].(string)
	// Normalize a private copy so concurrent consumers cannot share mutable maps.
	copy, err := normalizeSchemaMap(schema)
	if err != nil {
		return nil, fmt.Errorf("schema %q: %w", name, err)
	}
	resolved["schema"] = copy
	return resolved, nil
}

// namedOutputSchema selects author bytes without normalizing or copying them.
func namedOutputSchema(w *Workflow, output map[string]any) (map[string]any, bool, error) {
	name, named := output["schema"].(string)
	if !named {
		return nil, false, nil
	}
	schema, exists := w.Schemas[name]
	if !exists {
		return nil, true, fmt.Errorf("schema: unknown workflow-local schema %q", name)
	}
	return schema, true, nil
}

func validateNamedSchemas(w *Workflow) error {
	return validateNamedSchemasWith(w, nil)
}

func validateNamedSchemasWith(w *Workflow, preflight func(map[string]any) error) error {
	names := make([]string, 0, len(w.Schemas))
	for name := range w.Schemas {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		path := "schemas." + name
		if !idPattern.MatchString(name) {
			return fmt.Errorf("%s: invalid schema name", path)
		}
		if w.Schemas[name] == nil {
			return fmt.Errorf("%s: expected a schema mapping", path)
		}
		if preflight != nil {
			if err := preflight(w.Schemas[name]); err != nil {
				return err
			}
		}
		schema, err := normalizeSchemaMap(w.Schemas[name])
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err = validateNamedSchema(schema, path, 0); err != nil {
			return err
		}
		if _, err = compileJSONSchemaPatterns(schema); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

// Reject constraints the shared output validator cannot enforce. Legacy inline
// schemas retain their existing admission behavior.
func validateNamedSchema(schema map[string]any, path string, depth int) error {
	if depth > maxAgentOutputSchemaDepth {
		return fmt.Errorf("%s: maximum schema depth exceeded", path)
	}
	for key, value := range schema {
		field := path + "." + key
		invalid := func() error { return fmt.Errorf("%s: invalid schema keyword value", field) }
		expected := ""
		switch key {
		case "properties", "required", "additionalProperties":
			expected = "object"
		case "items", "maxItems":
			expected = "array"
		case "minLength", "maxLength":
			expected = "string"
		}
		if expected != "" && schemaType(schema) != expected {
			return fmt.Errorf("%s: requires type: %s", field, expected)
		}
		switch key {
		case "type":
			validType := func(value any) bool {
				text, ok := value.(string)
				return ok && (text == "object" || text == "array" || text == "string" || text == "integer" || text == "number" || text == "boolean" || text == "null")
			}
			if types, ok := value.([]any); ok {
				if len(types) != 2 || !validType(types[0]) || !validType(types[1]) || types[0] == types[1] || !schemaAllowsNull(schema) {
					return invalid()
				}
			} else if !validType(value) {
				return invalid()
			}
		case "title", "description", "$comment", "pattern":
			if _, ok := value.(string); !ok {
				return invalid()
			}
		case "properties":
			props, ok := value.(map[string]any)
			if !ok {
				return invalid()
			}
			for name, raw := range props {
				child, ok := raw.(map[string]any)
				if !ok {
					return fmt.Errorf("%s.%s: expected a schema mapping", field, name)
				}
				if err := validateNamedSchema(child, field+"."+name, depth+1); err != nil {
					return err
				}
			}
		case "items", "additionalProperties":
			if _, ok := value.(bool); ok && key == "additionalProperties" {
				continue
			}
			child, ok := value.(map[string]any)
			if !ok {
				return invalid()
			}
			if err := validateNamedSchema(child, field, depth+1); err != nil {
				return err
			}
		case "required", "enum":
			items, ok := value.([]any)
			if !ok || (key == "enum" && len(items) == 0) {
				return invalid()
			}
			if key == "required" {
				seen := map[string]bool{}
				for _, item := range items {
					text, ok := item.(string)
					if !ok || text == "" || text != strings.TrimSpace(text) || seen[text] {
						return invalid()
					}
					seen[text] = true
				}
			}
		case "minLength", "maxLength", "maxItems":
			// Zero upper bounds are not enforced by the historical validator.
			number, ok := asFloat(value)
			if !ok || number < 0 || (number == 0 && key != "minLength") || float64(schemaIntegerKeyword(schema, key)) != number {
				return invalid()
			}
		case "minimum":
			if schemaType(schema) != "number" && schemaType(schema) != "integer" {
				return fmt.Errorf("%s: requires type: number or integer", field)
			}
			if number, ok := asFloat(value); !ok || math.IsNaN(number) || math.IsInf(number, 0) {
				return invalid()
			}
		default:
			return fmt.Errorf("%s: unsupported schema keyword (references and composition are unsupported)", field)
		}
	}
	return nil
}

// Ordinary loading retains a private schema per occurrence, just as native-plan
// inspection does. Bound the aggregate graph before any occurrence is copied.
const maxNamedSchemaExpansionBytes = 32 << 20

func preflightNamedSchemaExpansion(w *Workflow, remaining *int64) error {
	weights := map[string]int64{}
	var visit func([]Step) error
	visit = func(steps []Step) error {
		for _, step := range steps {
			if output, ok := step.With["output"].(map[string]any); ok {
				schema, named, err := namedOutputSchema(w, output)
				// Preserve validation's field-specific diagnostics for bad names.
				if named && err == nil {
					name := output["schema"].(string)
					cost, cached := weights[name]
					if !cached {
						cost, err = nativePlanOutputWeightChecked(context.Background(), schema, maxNamedSchemaExpansionBytes)
						if err != nil {
							return fmt.Errorf("named schema expansion exceeds 32 MiB")
						}
						cost += 256 // private output wrapper and contract overhead
						weights[name] = cost
					}
					if cost > *remaining {
						return fmt.Errorf("named schema expansion exceeds 32 MiB")
					}
					*remaining -= cost
				}
			}
			for _, list := range [][]Step{step.OnResult, step.OnComplete, step.OnIncomplete, step.OnError, step.OnFailure, step.Finally, step.Parallel, step.Sequence} {
				if err := visit(list); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, job := range w.Jobs {
		if err := visit(job.Steps); err != nil {
			return err
		}
	}
	return nil
}
