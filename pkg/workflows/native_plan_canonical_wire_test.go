package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestCanonicalComparisonFullWriter(t *testing.T) {
	for _, raw := range []string{"", "{}", "[1,2]", "\"<>&\\u2028\""} {
		for _, actual := range []string{raw + "\n", "x" + raw + "\n", raw + "x\n", raw, raw + "\n\n"} {
			for chunk := 1; chunk <= len(actual)+1; chunk++ {
				w := nativeCanonicalComparison{expected: []byte(raw)}
				for offset := 0; offset < len(actual); offset += chunk {
					end := min(offset+chunk, len(actual))
					n, err := w.Write([]byte(actual[offset:end]))
					if err != nil || n != end-offset {
						t.Fatal("comparison interrupted encoder", n, err)
					}
				}
				if got := !w.different && w.offset == len(raw)+1; got != (actual == raw+"\n") {
					t.Fatal(raw, actual, chunk)
				}
			}
		}
	}
	for _, value := range []any{nil, map[string]any{"html": "<>&\u2028\u2029", "number": json.Number("1e100000")}, json.RawMessage(`{"z":2,"a":1}`), json.RawMessage(`{`)} {
		raw, oldErr := json.Marshal(value)
		equal, err := nativeCanonicalEncodingEqual(raw, value)
		snapshotDispatchErrors(t, oldErr, err)
		if oldErr == nil && !equal {
			t.Fatal("standard encoder differed")
		}
		_, err = nativeCanonicalEncodingEqual([]byte("deliberately different"), value)
		snapshotDispatchErrors(t, oldErr, err)
	}
}

func TestCanonicalHydrationWholeGraphOriginal(t *testing.T) {
	for _, kind := range []string{"ordinary", "nil-empty", "html", "invalid-utf8", "raw", "bad-text", "unreferenced", "missing-text", "depth"} {
		t.Run(kind, func(t *testing.T) {
			snap := compactSnapshotFixture(t)
			w := snap.Definitions["workflows/main.yml"]
			switch kind {
			case "nil-empty":
				w.Jobs["nil"] = Job{}
				w.Jobs["empty"] = Job{Steps: []Step{}}
			case "html":
				w.Jobs["review"].Steps[0].With = map[string]any{"<>&": "<>&\u2028\u2029"}
			case "invalid-utf8":
				w.Jobs["review"].Steps[0].With = map[string]any{"text": string([]byte{0xff, 'x'})}
			case "raw":
				w.Jobs["review"].Steps[0].With = map[string]any{"number": json.Number("1e100000"), "raw": json.RawMessage(` {"z":2,"a":1} `)}
			case "depth":
				var v any
				for range 132 {
					v = []any{v}
				}
				w.Jobs["review"].Steps[0].With = map[string]any{"deep": v}
			}
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				if kind == "depth" {
					return
				}
				t.Fatal(err)
			}
			switch kind {
			case "bad-text":
				for id := range defs.Text {
					defs.Text[id] = "changed"
					break
				}
			case "unreferenced":
				defs.Text[nativeSnapshotID([]byte("unused"))] = "unused"
			case "missing-text":
				for id := range defs.Text {
					delete(defs.Text, id)
					break
				}
			}
			old, oldErr := defs.originalCanonicalHydrate57(maxNativeSnapshotBytes)
			got, err := defs.hydrateCanonicalWithin(maxNativeSnapshotBytes)
			snapshotDispatchErrors(t, oldErr, err)
			if !reflect.DeepEqual(old, got) {
				t.Fatal("whole hydration graph/canonical/encoding differs")
			}
		})
	}
}

func TestCanonicalSnapshotSegmentsOriginalBytes(t *testing.T) {
	for _, kind := range []string{"ordinary", "nil-empty", "html", "raw", "invalid-utf8", "reserved-looking-text"} {
		t.Run(kind, func(t *testing.T) {
			snap := compactSnapshotFixture(t)
			switch kind {
			case "nil-empty":
				snap.Inputs = map[string]any{"nil": nil, "empty": []any{}, "object": map[string]any{}}
			case "html":
				snap.Inputs = map[string]any{"<>&\u2028": "<>&\u2029"}
			case "raw":
				snap.Inputs = map[string]any{"number": json.Number("-0.00000000001"), "raw": json.RawMessage(` {"z":1e100000,"a":9007199254740993} `)}
			case "invalid-utf8":
				snap.Inputs = map[string]any{"bad": string([]byte{0xff, 0xfe})}
			case "reserved-looking-text":
				snap.Inputs = map[string]any{"definitions": `,"definitions":null}`, "text": `{"native_plan":null}`}
			}
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			hydrated, err := defs.hydrateCanonical()
			if err != nil {
				t.Fatal(err)
			}
			defs, encoded := hydrated.canonical, hydrated.encoding
			before := bytes.Clone(encoded.raw)
			old, oldErr := snap.originalCanonicalMarshal57(defs, nil, &encoded)
			wire, err := snap.nativeJSONRetainedWire(defs, nil, &encoded)
			snapshotDispatchErrors(t, oldErr, err)
			if !wire.equal(old) || wire.digest() != digestBytes(old) || !bytes.Equal(wire.bytes(), old) {
				t.Fatal("whole canonical wire differs")
			}
			for _, damaged := range [][]byte{old[:len(old)-1], append(bytes.Clone(old), ' '), append([]byte{'x'}, old...)} {
				if wire.equal(damaged) {
					t.Fatal("wire accepted different full bytes")
				}
			}
			run := Run{ID: "id", OriginID: "origin", WorkflowRef: "workflows/main.yml"}
			oldOccurrence, oldErr := originalCanonicalOccurrence57(run, snap, defs, nil, &encoded)
			occurrence, err := nativePlanOccurrenceBytesRetained(run, snap, defs, nil, &encoded)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(oldOccurrence, occurrence) {
				t.Fatal("occurrence bytes differ")
			}
			out := wire.bytes()
			out[0] = 'x'
			if !bytes.Equal(before, encoded.raw) || !wire.equal(old) {
				t.Fatal("owning export mutated retained wire")
			}
		})
	}
}

func TestCanonicalCheckpointWholeOriginal(t *testing.T) {
	c := retainedCheckpointFixture(t, compactSnapshotFixture(t))
	for i, raw := range [][]byte{c.snapshot, append(bytes.Clone(c.snapshot), ' '), appendCheckpointField(c.snapshot, `"unknown":true`), appendCheckpointField(c.snapshot, `"definitions":null`), appendCheckpointField(c.snapshot, `"version":3`), []byte(`{"version":2,"definitions":null}`), []byte(`{"version":2,"definitions":{`)} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			var oldMember, member *nativePlanRetainedCheckpoint
			oldRun, oldSnap, oldErr := originalCanonicalDecode57(c.record, raw, c.generation, c.owner, true, &oldMember)
			run, snap, err := decodeNativePlanCheckpointRetained(c.record, raw, c.generation, c.owner, true, &member)
			snapshotDispatchErrors(t, oldErr, err)
			if !reflect.DeepEqual(oldRun, run) || !reflect.DeepEqual(oldSnap, snap) || !reflect.DeepEqual(oldMember, member) {
				t.Fatal("full receiver/checkpoint differs")
			}
		})
	}
}

func TestCanonicalSnapshotWireFallbackAndRefusal(t *testing.T) {
	for _, kind := range []string{"absent", "different-pointer", "json-callback", "invalid-raw", "depth"} {
		t.Run(kind, func(t *testing.T) {
			member := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, compactSnapshotFixture(t)))
			defs, encoded := member.canonical, member.encoding
			calls := 0
			switch kind {
			case "absent":
				encoded = nativeSnapshotEncoding{}
			case "different-pointer":
				copy := *defs
				defs = &copy
			case "json-callback":
				member.snapshot.Inputs = map[string]any{"callback": checkpointJSONEncoderTrap{calls: &calls}}
			case "invalid-raw":
				member.snapshot.Inputs = map[string]any{"raw": json.RawMessage(`{`)}
			case "depth":
				var deep any
				for range 132 {
					deep = []any{deep}
				}
				member.snapshot.Inputs = map[string]any{"depth": deep}
			}
			old, oldErr := member.snapshot.originalCanonicalMarshal57(defs, nil, &encoded)
			got, err := member.snapshot.marshalNativeJSONRetained(defs, nil, &encoded)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(old, got) || calls != 0 {
				t.Fatal("fallback/error/callback order differs")
			}
		})
	}
}

func TestCanonicalHydrationEncodingBoundOriginal(t *testing.T) {
	for _, target := range []int{maxNativeSnapshotEncodingBytes - 1, maxNativeSnapshotEncodingBytes, maxNativeSnapshotEncodingBytes + 1} {
		t.Run(fmt.Sprint(target), func(t *testing.T) {
			snap := compactSnapshotFixture(t)
			d := snap.Definitions["workflows/main.yml"].Jobs["review"].Steps[0].Definition
			d.DeveloperInstructions = "padding"
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(defs)
			if err != nil {
				t.Fatal(err)
			}
			d.DeveloperInstructions = strings.Repeat("x", target-len(raw)+len("padding"))
			defs, err = compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			old, oldErr := defs.originalCanonicalHydrate57(maxNativeSnapshotBytes)
			got, err := defs.hydrateCanonicalWithin(maxNativeSnapshotBytes)
			snapshotDispatchErrors(t, oldErr, err)
			if !reflect.DeepEqual(old, got) || (len(got.encoding.raw) != 0) != (target <= maxNativeSnapshotEncodingBytes) {
				t.Fatal("encoding cap/graph changed")
			}
		})
	}
}

func TestCanonicalFamilyProjectionScopeAndExposure(t *testing.T) {
	first := &NativePlanEnvelopeSnapshotVerifier{definitions: map[string]any{"value": json.Number("1.0")}}
	second := &NativePlanEnvelopeSnapshotVerifier{definitions: map[string]any{"value": json.Number("2")}}
	family := &nativePlanFamilyComparison{}
	if !family.equalProjection(first, map[string]any{"value": json.Number("1")}) || !family.equalProjection(first, map[string]any{"value": json.Number("1e0")}) {
		t.Fatal("semantic number comparison changed")
	}
	if family.equalProjection(second, map[string]any{"value": json.Number("1")}) || !family.equalProjection(second, map[string]any{"value": json.Number("2")}) {
		t.Fatal("different projections shared encoding")
	}
	if family.equalProjection(first, map[string]any{"value": json.Number("3")}) {
		t.Fatal("changed member blessed")
	}
	member := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, compactSnapshotFixture(t)))
	member.family = family
	callback := NativePlanVerifierFunc(func(_ context.Context, _ *NativePlanCapture, _ json.RawMessage, _ Run, _ Snapshot) error {
		if family.projection != nil || family.left != nil || family.parsed != nil || member.canonical != nil || member.encoding.raw != nil {
			t.Fatal("encoding survived public exposure")
		}
		first.definitions.(map[string]any)["value"] = json.Number("4")
		return nil
	})
	if err := verifyNativePlanRetained(t.Context(), callback, nil, nil, member.run, member.snapshot, member); err != nil {
		t.Fatal(err)
	}
	if family.equal(first.definitions, map[string]any{"value": json.Number("1")}) || !family.equal(first.definitions, map[string]any{"value": json.Number("4")}) {
		t.Fatal("generic mutable fallback stale")
	}
}
