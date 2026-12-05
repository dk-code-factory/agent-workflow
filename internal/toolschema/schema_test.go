package toolschema

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReferenceCyclesAndRecursiveValues(t *testing.T) {
	for _, tc := range []struct {
		name, schema, input string
		valid               bool
	}{
		{"self", `{"type":"object","$ref":"#"}`, `{}`, false},
		{"mutual-definitions", `{"$defs":{"a":{"$ref":"#/$defs/b"},"b":{"$ref":"#/$defs/a"}},"$ref":"#/$defs/a"}`, `{}`, false},
		{"allOf", `{"allOf":[{"$ref":"#"}]}`, `{}`, false},
		{"anyOf", `{"anyOf":[{"$ref":"#"}]}`, `{}`, false},
		{"dependentSchemas", `{"dependentSchemas":{"x":{"$ref":"#"}}}`, `{"x":1}`, false},
		{"dynamic", `{"$dynamicAnchor":"node","$dynamicRef":"#node"}`, `{}`, false},
		{"anchor", `{"$anchor":"node","$ref":"#node"}`, `{}`, false},
		{"nested-id", `{"$id":"https://example.invalid/root","$defs":{"node":{"$id":"node","$ref":"node"}},"$ref":"node"}`, `{}`, false},
		{"property-recursion", `{"type":"object","properties":{"next":{"$ref":"#"}}}`, `{"next":{"next":{}}}`, true},
		{"property-invalid", `{"type":"object","properties":{"next":{"$ref":"#"}}}`, `{"next":3}`, false},
		{"array-recursion", `{"type":"array","items":{"$ref":"#"}}`, `[[[]],[]]`, true},
		{"dynamic-property", `{"$dynamicAnchor":"node","type":"object","properties":{"next":{"$dynamicRef":"#node"}}}`, `{"next":{}}`, true},
		{"escaped-pointer", `{"$defs":{"a/b":{"type":"object","properties":{"next":{"$ref":"#/$defs/a~1b"}}}},"$ref":"#/$defs/a~1b"}`, `{"next":{}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema, err := Compile([]byte(tc.schema))
			if err != nil {
				if tc.valid {
					t.Fatal(err)
				}
				return
			}
			var input any
			if err := json.Unmarshal([]byte(tc.input), &input); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(input); (err == nil) != tc.valid {
				t.Fatalf("valid=%v: %v", tc.valid, err)
			}
		})
	}
}

func TestExternalResourcesCannotBeLoaded(t *testing.T) {
	for _, ref := range []string{"https://example.invalid/schema", "file:///etc/passwd"} {
		if _, err := Compile([]byte(`{"type":"object","$ref":"` + ref + `"}`)); err == nil || !strings.Contains(err.Error(), "external tool schema resources are disabled") {
			t.Fatal(ref, err)
		}
	}
}

// Negation may invert a failed cyclic branch. Whichever validity it produces,
// recursive references must terminate without exhausting the controller stack.
func TestCyclicNegationTerminates(t *testing.T) {
	schema, err := Compile([]byte(`{"not":{"$ref":"#"}}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = schema.Validate(map[string]any{})
}
