//go:build go1.27 && goexperiment.jsonv2

package workflows

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
)

// Keep the same standard tokenizer used by encoding/json in this build and
// the original decoded-name map for each object. Allow duplicate names in the
// tokenizer so it does not also retain an unquoted-name arena and name map.
// Only scalar value tokens avoid the caller-side interface/string conversions;
// object names still use String and the original fresh duplicate-name check.
//
// Typed decoding remains a separate, unchanged pass after this complete walk.
// No validation state or borrowed token survives the call.
func nativePlanValidateJSON(raw []byte, maxDepth int) error {
	d := jsontext.NewDecoder(bytes.NewBuffer(raw), json.DefaultOptionsV1(), jsontext.AllowDuplicateNames(true))
	return nativePlanValidateJSONTokens(d, maxDepth)
}

func nativePlanValidateJSONTokens(d *jsontext.Decoder, maxDepth int) error {
	var walk func(int) error
	walk = func(depth int) error {
		// Match the original recursive guard before reading a disallowed value,
		// including an object value's colon or whitespace. Array More only peeks.
		if depth > maxDepth {
			return nativePlanInvalid()
		}
		token, err := d.ReadToken()
		if err != nil {
			return nativePlanInvalid()
		}
		switch token.Kind() {
		case '{':
			seen := map[string]bool{}
			for d.PeekKind() != '}' {
				key, err := d.ReadToken()
				if err != nil || key.Kind() != '"' {
					return nativePlanInvalid()
				}
				name := key.String()
				if seen[name] {
					return nativePlanInvalid()
				}
				seen[name] = true
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for d.PeekKind() != ']' {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		case '}', ']':
			return nativePlanInvalid()
		default:
			return nil
		}
		_, err = d.ReadToken()
		return err
	}
	if err := walk(0); err != nil {
		return nativePlanInvalid()
	}
	if _, err := d.ReadToken(); err != io.EOF {
		return nativePlanInvalid()
	}
	return nil
}
