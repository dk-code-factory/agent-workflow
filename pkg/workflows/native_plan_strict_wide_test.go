package workflows

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func nativePlanWideFields(width, keyBytes int) map[string]any {
	fields := make(map[string]any, width)
	for i := range width {
		fields[fmt.Sprintf("%08d", i)+strings.Repeat("k", keyBytes-8)] = false
	}
	return fields
}
func nativePlanWideJSON(tb testing.TB, width, keyBytes int) []byte {
	tb.Helper()
	raw, err := json.Marshal(nativePlanWideFields(width, keyBytes))
	if err != nil {
		tb.Fatal(err)
	}
	return raw
}
func TestNativePlanStrictWideNames(t *testing.T) {
	for _, width := range []int{65, 257, 1024} {
		for _, keyBytes := range []int{16, 1024} {
			t.Run(fmt.Sprintf("width=%d/keybytes=%d", width, keyBytes), func(t *testing.T) {
				raw := nativePlanWideJSON(t, width, keyBytes)
				compareNativePlanStrictJSON(t, raw, 128)
				var value map[string]any
				if err := nativePlanStrictJSONDepth(raw, &value, 128); err != nil || len(value) != width {
					t.Fatal("valid wide object refused", len(value), err)
				}
				for _, i := range []int{0, width / 2, width - 1} {
					key, _ := json.Marshal(fmt.Sprintf("%08d", i) + strings.Repeat("k", keyBytes-8))
					escaped := bytes.Replace(key, []byte("k"), []byte(`\u006b`), 1)
					duplicate := appendCheckpointField(raw, string(escaped)+`:null`)
					compareNativePlanStrictJSON(t, duplicate, 128)
					if err := nativePlanStrictJSONDepth(duplicate, &value, 128); err == nil {
						t.Fatal("escaped duplicate accepted")
					}
				}
				for _, corrupt := range [][]byte{raw[:len(raw)-1], append(bytes.Clone(raw), []byte(` {}`)...), appendCheckpointField(raw, `"broken":`)} {
					compareNativePlanStrictJSON(t, corrupt, 128)
					if err := nativePlanStrictJSONDepth(corrupt, &value, 128); err == nil {
						t.Fatal("corrupt wide object accepted")
					}
				}
			})
		}
	}
}

func TestCheckpointWideOutputsKeepStrictCanonicalChecks(t *testing.T) {
	var fixture checkpointDecoderCase
	for _, c := range checkpointDecoderCases(t) {
		if c.name == "v2_small" {
			fixture = c
			break
		}
	}
	if fixture.name == "" {
		t.Fatal("missing fixture")
	}
	run := Run{Generation: fixture.generation, Owner: fixture.owner}
	if err := decodeRunRecord(fixture.record, &run); err != nil {
		t.Fatal(err)
	}
	run.Outputs = nativePlanWideFields(257, 1024)
	// Both false and null are scalar values whose keys remain independently checked.
	run.Outputs["00000000"+strings.Repeat("k", 1016)] = nil
	raw, err := marshalRunRecord(&run)
	if err != nil {
		t.Fatal(err)
	}
	fixture.record = raw
	compareCheckpointDecoders(t, fixture, true)
	if got, _, err := decodeNativePlanCheckpoint(raw, fixture.snapshot, fixture.generation, fixture.owner, true); err != nil || len(got.Outputs) != 257 {
		t.Fatal("valid wide checkpoint refused", err)
	}
	// The normal run decoder accepts duplicate names; the independent strict pass
	// must still refuse an escaped duplicate nested under Outputs before canonical
	// byte comparison. Preserve the entire remaining record and its field order.
	key := `"00000000` + strings.Repeat("k", 1016) + `"`
	duplicate := `"00000000\u006b` + strings.Repeat("k", 1015) + `":false,` + key + `:null`
	fixture.record = bytes.Replace(raw, []byte(key+`:null`), []byte(duplicate), 1)
	if bytes.Equal(raw, fixture.record) {
		t.Fatal("duplicate fixture did not change")
	}
	compareCheckpointDecoders(t, fixture, true)
	if _, _, err := decodeNativePlanCheckpoint(fixture.record, fixture.snapshot, fixture.generation, fixture.owner, true); err == nil {
		t.Fatal("duplicate output key accepted")
	}
}

// Keep the long-key objects paired on exactly the same bytes. The 1MiB largest
// object is bounded and exercises the supported wire shape without a huge map.
func BenchmarkNativePlanStrictWideNames(b *testing.B) {
	for _, width := range []int{4, 256, 1024} {
		for _, keyBytes := range []int{16, 1024} {
			raw := nativePlanWideJSON(b, width, keyBytes)
			b.Run(fmt.Sprintf("width=%d/keybytes=%d", width, keyBytes), func(b *testing.B) {
				b.Logf("bytes=%d sha256=%x", len(raw), sha256.Sum256(raw))
				for _, fn := range []struct {
					name   string
					decode func([]byte, any, int) error
				}{{"original", originalNativePlanStrictJSONDepth}, {"current", nativePlanStrictJSONDepth}} {
					b.Run(fn.name, func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							var value any
							if err := fn.decode(raw, &value, 128); err != nil {
								b.Fatal(err)
							}
						}
					})
				}
			})
		}
	}
}
