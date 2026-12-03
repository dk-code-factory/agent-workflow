package workflows

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Frozen from 31ad1dfffad01637dc3551d6e5c1f137b457601a: preserve this oracle
// independently of both production tokenizer implementations.
func originalNativePlanStrictJSONDepth(raw []byte, value any, maxDepth int) error {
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
	d = json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return nativePlanInvalid()
	}
	return nil
}

func compareNativePlanStrictJSON(t *testing.T, raw []byte, depth int) {
	t.Helper()
	input := bytes.Clone(raw)
	old, current := map[string]any{"retained": true}, map[string]any{"retained": true}
	oldErr := originalNativePlanStrictJSONDepth(raw, &old, depth)
	err := nativePlanStrictJSONDepth(raw, &current, depth)
	if !bytes.Equal(raw, input) {
		t.Fatal("validation changed its input")
	}
	if !reflect.DeepEqual(oldErr, err) || !reflect.DeepEqual(old, current) {
		t.Fatalf("raw=%q depth=%d: errors %#v %#v values %#v %#v", raw, depth, oldErr, err, old, current)
	}
}
func nativePlanStrictJSONCorpus() [][]byte {
	out := markerPresenceCorpus()
	for _, s := range []string{`{"x":1,"X":2}`, `{"":1,"":2}`, `{"x":1,"\u0078":2}`, `{"\ud800":1,"\ufffd":2}`, `{"\ud800":1,"\ud801":2}`, `{"\ud800\udc00":1,"𐀀":2}`, `{"n":1e9999}`, `{"n":-0}`, `{"n":9007199254740993}`, `{"a":[{},[null]]}`} {
		out = append(out, []byte(s))
	}
	for _, n := range []int{0, 1, 63, 64, 65, 127, 128, 129} {
		out = append(out, []byte(strings.Repeat("[", n)+`0`+strings.Repeat("]", n)))
		out = append(out, []byte(strings.Repeat(`{"x":`, n)+`{}`+strings.Repeat("}", n)))
	}
	for _, width := range []int{2, 8, 9, 32, 257} {
		var fields []string
		for i := range width {
			fields = append(fields, fmt.Sprintf(`"name%d":0`, i))
		}
		out = append(out, []byte("{"+strings.Join(fields, ",")+"}"))
		out = append(out, []byte("{"+strings.Join(fields, ",")+`,"nam\u00650":1}`))
	}
	out = append(out, []byte("{\"\xff\":1,\"\ufffd\":2}"))
	return out
}
func TestNativePlanStrictJSONDifferential(t *testing.T) {
	for i, raw := range nativePlanStrictJSONCorpus() {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			for _, d := range []int{-1, 0, 1, 63, 64, 65, 127, 128, 129} {
				compareNativePlanStrictJSON(t, raw, d)
			}
		})
	}
	base := []byte(`{"a":{"n":9007199254740993,"s":"x"},"b":[true,null,{}]}`)
	for i := range base {
		compareNativePlanStrictJSON(t, base[:i], 128)
		for v := range 256 {
			raw := bytes.Clone(base)
			raw[i] = byte(v)
			compareNativePlanStrictJSON(t, raw, 128)
		}
	}
}
func FuzzNativePlanStrictJSON(f *testing.F) {
	for _, raw := range nativePlanStrictJSONCorpus() {
		f.Add(raw, 128)
	}
	f.Fuzz(func(t *testing.T, raw []byte, depth int) {
		if depth < -1 || depth > 256 {
			depth = 128
		}
		compareNativePlanStrictJSON(t, raw, depth)
	})
}

func BenchmarkNativePlanStrictJSONDepth(b *testing.B) {
	cases := checkpointDecoderCases(b)
	if dir := os.Getenv("AGENT_WORKFLOW_CHECKPOINT_CAPTURE"); dir != "" {
		for _, file := range []string{"root-snapshot.json", "largest_child-record.json", "largest_child-snapshot.json"} {
			raw, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				b.Fatal(err)
			}
			cases = append(cases, checkpointDecoderCase{name: file, snapshot: raw})
		}
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.Logf("input-sha256=%x bytes=%d", sha256.Sum256(c.snapshot), len(c.snapshot))
			for _, fn := range []struct {
				name   string
				decode func([]byte, any, int) error
			}{{"original", originalNativePlanStrictJSONDepth}, {"current", nativePlanStrictJSONDepth}} {
				b.Run(fn.name, func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(c.snapshot)))
					for b.Loop() {
						var v any
						if err := fn.decode(c.snapshot, &v, 128); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

type nativePlanStrictJSONProbe struct {
	calls int
	raw   []byte
}

func (p *nativePlanStrictJSONProbe) UnmarshalJSON(raw []byte) error {
	p.calls++
	p.raw = bytes.Clone(raw)
	return fmt.Errorf("probe decode failure")
}
func TestNativePlanStrictJSONTypedDecodeOrder(t *testing.T) {
	for _, raw := range nativePlanStrictJSONCorpus() {
		oldProbe, currentProbe := nativePlanStrictJSONProbe{}, nativePlanStrictJSONProbe{}
		oldErr := originalNativePlanStrictJSONDepth(raw, &oldProbe, 128)
		err := nativePlanStrictJSONDepth(raw, &currentProbe, 128)
		if !reflect.DeepEqual(oldErr, err) || !reflect.DeepEqual(oldProbe, currentProbe) {
			t.Fatalf("callback behavior changed for %q: %#v %#v", raw, oldProbe, currentProbe)
		}
		old, current := struct {
			X int         `json:"x"`
			N json.Number `json:"n"`
		}{X: 17}, struct {
			X int         `json:"x"`
			N json.Number `json:"n"`
		}{X: 17}
		oldErr = originalNativePlanStrictJSONDepth(raw, &old, 128)
		err = nativePlanStrictJSONDepth(raw, &current, 128)
		if !reflect.DeepEqual(oldErr, err) || !reflect.DeepEqual(old, current) {
			t.Fatalf("typed partial value or error changed for %q", raw)
		}
	}
}
