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
// tokenizer compares decoded names itself, avoiding the caller-side Token
// interface/string conversions and extra per-object name map. Its internal
// name tracking may still allocate strings and maps for wide objects.
//
// Typed decoding remains a separate, unchanged pass after this complete walk.
// No validation state or borrowed token survives the call.
func nativePlanValidateJSON(raw []byte, maxDepth int) error {
	d := jsontext.NewDecoder(bytes.NewBuffer(raw), json.DefaultOptionsV1(), jsontext.AllowDuplicateNames(false))
	return nativePlanValidateJSONTokens(d, maxDepth)
}

func nativePlanValidateJSONTokens(d *jsontext.Decoder, maxDepth int) error {
	for {
		depth := d.StackDepth()
		kind, index := d.StackIndex(depth)
		if depth > maxDepth {
			// Match the recursive walk's guard before Token consumes a value.
			// More only peeks past whitespace/separators; it does not scan a
			// potentially large escaped string or numeric payload. Object
			// names and closing delimiters are not recursive value calls.
			// After an object name, the old walk guards before reading even
			// the colon or value whitespace. Arrays first call More to peek.
			if depth == 0 || kind == '{' && index%2 == 1 {
				return nativePlanInvalid()
			}
			next := d.PeekKind()
			name := kind == '{' && index%2 == 0 && next == '"'
			if !name && next != '}' && next != ']' {
				return nativePlanInvalid()
			}
		}
		if _, err := d.ReadToken(); err != nil {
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
