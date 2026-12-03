package workflows

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Frozen pre-change predicate: keep the RawMessage copy to test the exact
// standard-decoder acceptance and decoded-key matching being optimized.
func originalNativePlanJSONField(raw []byte, name string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for field := range fields {
		if strings.EqualFold(field, name) {
			return true
		}
	}
	return false
}

func markerPresenceCorpus() [][]byte {
	cases := []string{
		`null`, `{}`, `[]`, `true`, `42`, `"native_plan"`,
		`{"native_plan":null}`, `{"NATIVE_PLAN":false}`,
		`{"native_pla\u006e":{}}`, `{"native_plan":0,"native_plan":1}`,
		`{"native_plan":null,"NATIVE_PLAN":[]}`,
		`{"nested":{"native_plan":true}}`, `{"text":"native_plan"}`,
		`{"native_plan_owner":null,"native_plan_sha":1e9999}`,
		`{"native_plan":9007199254740993}`, `{"native_plan":-0}`,
		`{"native_plan":true} {}`, `{"native_plan":true}x`,
		`{"native_plan":true,"broken":}`, `{"native_plan":true,}`,
		`{"native_plan":true,"broken":"\x"}`, `{"native_plan":NaN}`,
		`{"native_plan":01}`, `{"native_plan":true`,
		`{"native_plan":true,"ſ":1,"K":2}`, `{"\ud800":null}`,
		" \n{\"native_plan\":true}\t ",
	}
	var out [][]byte
	for _, s := range cases {
		out = append(out, []byte(s))
	}
	for _, depth := range []int{64, 128, 129, 9999, 10000} {
		out = append(out, []byte(`{"native_plan":`+strings.Repeat("[", depth)+`0`+strings.Repeat("]", depth)+`}`))
	}
	out = append(out, []byte("{\"native_plan\":\"\xff\"}"), []byte("{\"native_pla\xffn\":null}"))
	return out
}

func compareMarkerPresence(t *testing.T, raw []byte, name string) {
	t.Helper()
	if got, want := nativePlanJSONField(raw, name), originalNativePlanJSONField(raw, name); got != want {
		t.Fatalf("marker %q differs on %q: got %v want %v", name, raw, got, want)
	}
}

func TestNativePlanMarkerPresenceDifferential(t *testing.T) {
	for i, raw := range markerPresenceCorpus() {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			for _, name := range []string{"native_plan", "native_plan_owner", "native_plan_sha", "s", "k", "", "ſ", "K", "missing"} {
				compareMarkerPresence(t, raw, name)
			}
		})
	}
	// Mutations cover invalid UTF-8, truncated keys/values, delimiters and tails.
	base := []byte(`{"native_plan":null,"native_plan_owner":{},"other":[1,true,"x"]}`)
	for i := range base {
		compareMarkerPresence(t, base[:i], "native_plan")
		for value := 0; value < 256; value++ {
			raw := bytes.Clone(base)
			raw[i] = byte(value)
			compareMarkerPresence(t, raw, "native_plan")
		}
	}
}

func FuzzNativePlanMarkerPresence(f *testing.F) {
	for _, raw := range markerPresenceCorpus() {
		f.Add(raw, "native_plan")
	}
	f.Fuzz(func(t *testing.T, raw []byte, name string) { compareMarkerPresence(t, raw, name) })
}

func BenchmarkNativePlanMarkerPresence(b *testing.B) {
	for _, c := range checkpointDecoderCases(b) {
		b.Run(c.name, func(b *testing.B) {
			for _, input := range []struct {
				name   string
				raw    []byte
				marker string
			}{
				{"record", c.record, "native_plan_owner"},
				{"snapshot", c.snapshot, "native_plan"},
			} {
				b.Run(input.name, func(b *testing.B) {
					b.Logf("fixture-sha256=%x", sha256.Sum256(input.raw))
					for _, fn := range []struct {
						name  string
						match func([]byte, string) bool
					}{
						{"original", originalNativePlanJSONField}, {"current", nativePlanJSONField},
					} {
						b.Run(fn.name, func(b *testing.B) {
							b.ReportAllocs()
							for b.Loop() {
								fn.match(input.raw, input.marker)
							}
						})
					}
				})
			}
		})
	}
}
