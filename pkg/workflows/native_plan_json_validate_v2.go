//go:build go1.27 && goexperiment.jsonv2

package workflows

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
)

// Keep the same standard tokenizer used by encoding/json in this build. V1
// options preserve replacement of invalid UTF-8 and unpaired surrogates. The
// tokenizer compares decoded names itself, so scalars and names need no Go
// interface/string materialization or separate per-object map.
//
// Typed decoding remains a separate, unchanged pass after this complete walk.
// No validation state or borrowed token survives the call.
func nativePlanValidateJSON(raw []byte, maxDepth int) error {
	d := jsontext.NewDecoder(bytes.NewBuffer(raw), json.DefaultOptionsV1(), jsontext.AllowDuplicateNames(false))
	for {
		depth := d.StackDepth()
		kind, index := d.StackIndex(depth)
		token, err := d.ReadToken()
		if err != nil {
			return nativePlanInvalid()
		}
		k := token.Kind()
		// Names and closing delimiters are not recursive value calls in the old walk.
		name := kind == '{' && index%2 == 0 && k == '"'
		if !name && k != '}' && k != ']' && depth > maxDepth {
			return nativePlanInvalid()
		}
		if d.StackDepth() == 0 {
			break
		}
	}
	if _, err := d.ReadToken(); err != io.EOF {
		return nativePlanInvalid()
	}
	return nil
}
