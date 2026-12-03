//go:build go1.27 && goexperiment.jsonv2

package workflows

import (
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"strings"
	"testing"
)

// Return the prefix separately so lookahead can see the first scalar byte
// without fetching its body. No wall-clock or large allocation assertion is
// needed to distinguish peeking from ReadToken's complete scalar consumption.
type nativePlanDepthBoundaryReader struct {
	prefix    string
	body      string
	bodyReads int
}

func (r *nativePlanDepthBoundaryReader) Read(p []byte) (int, error) {
	if r.prefix != "" {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	r.bodyReads++
	if r.body == "" {
		return 0, io.EOF
	}
	n := copy(p, r.body)
	r.body = r.body[n:]
	return n, nil
}

func TestNativePlanStrictDepthRefusesBeforeScalarBody(t *testing.T) {
	for _, c := range []struct {
		name, prefix, body string
		limit              int
	}{
		{"array-escaped-string", `["`, strings.Repeat(`\u0061`, 1024) + `"]`, 0},
		{"object-escaped-string", `{"payload":"`, strings.Repeat(`\u0061`, 1024) + `"}`, 0},
		{"object-value-separator", `{"payload"`, ":" + strings.Repeat(" ", 4096) + `"value"}`, 0},
		{"array-number", `[1`, strings.Repeat(`0`, 4096) + `]`, 0},
		{"snapshot-depth", `{"metadata":{"x":` + strings.Repeat(`[`, 127) + `"`, strings.Repeat(`\u0061`, 1024) + `"` + strings.Repeat(`]`, 127) + `}}`, 128},
	} {
		t.Run(c.name, func(t *testing.T) {
			reader := &nativePlanDepthBoundaryReader{prefix: c.prefix, body: c.body}
			decoder := jsontext.NewDecoder(reader, json.DefaultOptionsV1(), jsontext.AllowDuplicateNames(false))
			if err := nativePlanValidateJSONTokens(decoder, c.limit); err == nil || err.Error() != "invalid_retained_native_plan" {
				t.Fatal("depth refusal changed", err)
			}
			if reader.bodyReads != 0 || reader.body != c.body {
				t.Fatalf("disallowed scalar body was read: %d reads", reader.bodyReads)
			}
			// Exercise the byte-backed production entry as well as its token boundary.
			var value any
			if err := nativePlanStrictJSONDepth([]byte(c.prefix+c.body), &value, c.limit); err == nil || value != nil {
				t.Fatal("disallowed value reached typed decode", err, value)
			}
		})
	}
}
