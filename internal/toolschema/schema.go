// Package toolschema compiles untrusted tool schemas without loading external
// resources. Its validator detects reference cycles at the same instance
// location, while permitting recursive properties and array items.
package toolschema

import (
	"bytes"
	"fmt"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

type noExternalResources struct{}

func (noExternalResources) Load(string) (any, error) {
	return nil, fmt.Errorf("external tool schema resources are disabled")
}

func Compile(raw []byte) (*jsonschema.Schema, error) {
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(noExternalResources{})
	const location = "urn:agent-workflow:tool-input"
	if err := compiler.AddResource(location, document); err != nil {
		return nil, err
	}
	return compiler.Compile(location)
}
