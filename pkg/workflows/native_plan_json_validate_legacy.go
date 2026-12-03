//go:build !go1.27 || !goexperiment.jsonv2

package workflows

import (
	"bytes"
	"encoding/json"
	"io"
)

func nativePlanValidateJSON(raw []byte, maxDepth int) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > maxDepth {
			return nativePlanInvalid()
		}
		t, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := t.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				name, ok := key.(string)
				if err != nil || !ok || seen[name] {
					return nativePlanInvalid()
				}
				seen[name] = true
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		default:
			return nativePlanInvalid()
		}
		_, err = d.Token()
		return err
	}
	if err := walk(0); err != nil {
		return nativePlanInvalid()
	}
	if _, err := d.Token(); err != io.EOF {
		return nativePlanInvalid()
	}
	return nil
}
