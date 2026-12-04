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

func TestNativeSnapshotEncodingOriginalBytes(t *testing.T) {
	for _, name := range []string{"ordinary", "nil-empty", "html", "invalid-utf8", "raw-number-order"} {
		t.Run(name, func(t *testing.T) {
			snap := compactSnapshotFixture(t)
			w := snap.Definitions["workflows/main.yml"]
			switch name {
			case "nil-empty":
				w.Jobs["nil"] = Job{}
				w.Jobs["empty"] = Job{Steps: []Step{}}
				snap.Inputs = map[string]any{"nil": nil, "array": []any{}, "object": map[string]any{}}
			case "html":
				w.Jobs["review"].Steps[0].With = map[string]any{"<>&\u2028\u2029": "<>&\u2028\u2029"}
				snap.Inputs = map[string]any{"html": "<>&\u2028\u2029"}
			case "invalid-utf8":
				w.Jobs["review"].Steps[0].With = map[string]any{"bad": string([]byte{0xff, 'x', 0xfe})}
				snap.Inputs = map[string]any{"bad": string([]byte{0xff, 'x'})}
			case "raw-number-order":
				w.Jobs["review"].Steps[0].With = map[string]any{"z": json.RawMessage(` { "z": 1e100000, "a":9007199254740993, "html":"<>&" } `), "a": json.Number("-0.00000000000000000001")}
				snap.Inputs = map[string]any{"raw": json.RawMessage(`{"z":2,"a":1}`)}
			}
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			hydrated, err := defs.hydrateCanonical()
			if err != nil {
				t.Fatal(err)
			}
			encoded := hydrated.encoding
			defs = hydrated.canonical
			if !encoded.matches(defs) {
				t.Fatal("small original encoding not retained")
			}
			originalDefinitions, err := json.Marshal(defs)
			if err != nil || !bytes.Equal(encoded.raw, originalDefinitions) {
				t.Fatal("original definition bytes differ", err)
			}
			var weight nativeSnapshotWeightDebit
			old, oldErr := originalFamilyMarshal873(snap, defs)
			got, err := snap.marshalNativeJSONRetained(defs, &weight, &encoded)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(old, got) {
				t.Fatal("full raw-vs-typed encoding differs")
			}
			// The second call also exercises successful original-pointer weight debit.
			got, err = snap.marshalNativeJSONRetained(defs, &weight, &encoded)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(old, got) {
				t.Fatal("repeat differs")
			}
			oldOccurrence, oldErr := originalRetainedOccurrence873(Run{ID: "id", OriginID: "origin"}, snap)
			gotOccurrence, err := nativePlanOccurrenceBytesRetained(Run{ID: "id", OriginID: "origin"}, snap, defs, &weight, &encoded)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(oldOccurrence, gotOccurrence) {
				t.Fatal("occurrence differs")
			}
		})
	}
}

func TestNativeSnapshotEncodingCapAndPointerFallback(t *testing.T) {
	for _, target := range []int{maxNativeSnapshotEncodingBytes - 1, maxNativeSnapshotEncodingBytes, maxNativeSnapshotEncodingBytes + 1} {
		t.Run(fmt.Sprint(target), func(t *testing.T) {
			snap := compactSnapshotFixture(t)
			definition := snap.Definitions["workflows/main.yml"].Jobs["review"].Steps[0].Definition
			definition.DeveloperInstructions = "padding"
			base, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(base)
			if err != nil {
				t.Fatal(err)
			}
			definition.DeveloperInstructions = strings.Repeat("x", target-len(raw)+len("padding"))
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			raw, err = json.Marshal(defs)
			if err != nil || len(raw) != target {
				t.Fatal("exact encoded size", len(raw), target, err)
			}
			hydrated, err := defs.hydrateCanonical()
			if err != nil {
				t.Fatal(err)
			}
			defs = hydrated.canonical
			if hydrated.encoding.matches(defs) != (target <= maxNativeSnapshotEncodingBytes) {
				t.Fatal("cap eligibility changed")
			}
			old, oldErr := originalFamilyMarshal873(snap, defs)
			got, err := snap.marshalNativeJSONRetained(defs, nil, &hydrated.encoding)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(old, got) {
				t.Fatal("cap boundary bytes differ")
			}
			if target > maxNativeSnapshotEncodingBytes && hydrated.encoding.raw != nil {
				t.Fatal("over-cap buffer retained")
			}
		})
	}
	t.Run("different-pointer", func(t *testing.T) {
		member := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, compactSnapshotFixture(t)))
		other := *member.canonical
		other.Text = map[string]string{"different": "typed fallback must observe this graph"}
		if member.encoding.matches(&other) {
			t.Fatal("mismatched pointer accepted")
		}
		old, oldErr := originalFamilyMarshal873(member.snapshot, &other)
		got, err := member.snapshot.marshalNativeJSONRetained(&other, nil, &member.encoding)
		snapshotDispatchErrors(t, oldErr, err)
		if !bytes.Equal(old, got) {
			t.Fatal("different-pointer typed fallback differs")
		}
	})
}

func TestNativeSnapshotEncodingRefusalsAndExposure(t *testing.T) {
	for _, name := range []string{"json", "typednil-json", "text", "native-assets", "depth", "invalid-raw"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			var value any
			switch name {
			case "json":
				value = checkpointJSONEncoderTrap{calls: &calls}
			case "typednil-json":
				value = (*snapshotPointerJSONTrap)(nil)
			case "text":
				value = checkpointTextEncoderTrap{calls: &calls}
			case "native-assets":
				value = &AssetBundle{nativePlanAssets: &nativePlanAssetView{}}
			case "depth":
				for range 130 {
					value = []any{value}
				}
			case "invalid-raw":
				value = json.RawMessage(`{`)
			}
			member := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, compactSnapshotFixture(t)))
			member.snapshot.Inputs = map[string]any{"fresh": value}
			old, oldErr := originalFamilyMarshal873(member.snapshot, member.canonical)
			got, err := member.snapshot.marshalNativeJSONRetained(member.canonical, &member.weight, &member.encoding)
			snapshotDispatchErrors(t, oldErr, err)
			if !bytes.Equal(old, got) || err == nil {
				t.Fatal("fresh envelope refusal changed")
			}
			if calls != 0 {
				t.Fatal("refused encoder invoked")
			}
			// Definition refusals occur before the original encoder/capture as well.
			defs := &nativeSnapshotDefinitions{Workflows: map[string]*nativeSnapshotWorkflow{"x": {Workflow: &Workflow{}, Jobs: map[string]nativeSnapshotJob{"j": {Steps: []nativeSnapshotStep{{Step: Step{With: map[string]any{"value": value}}}}}}}}}
			hydrated, err := defs.hydrateCanonical()
			if err == nil || hydrated != nil || calls != 0 {
				t.Fatal("definition refusal bypassed", err, calls)
			}
		})
	}
	t.Run("public-mutation", func(t *testing.T) {
		member := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, compactSnapshotFixture(t)))
		if !member.encoding.matches(member.canonical) {
			t.Fatal("missing fresh encoding")
		}
		before := bytes.Clone(member.encoding.raw)
		custom := NativePlanVerifierFunc(func(_ context.Context, _ *NativePlanCapture, _ json.RawMessage, _ Run, snap Snapshot) error {
			if member.encoding.raw != nil || member.encoding.definitions != nil {
				t.Fatal("encoded proof survived public exposure")
			}
			snap.Definitions["workflows/main.yml"].Jobs["review"].Steps[0].Definition.Model = "after-public-exposure"
			return nil
		})
		if err := verifyNativePlanRetained(t.Context(), custom, nil, nil, member.run, member.snapshot, member); err != nil {
			t.Fatal(err)
		}
		fresh, err := compactNativeDefinitions(t.Context(), member.snapshot.Definitions)
		if err != nil {
			t.Fatal(err)
		}
		after, err := json.Marshal(fresh)
		if err != nil || bytes.Equal(before, after) {
			t.Fatal("public graph change not observed")
		}
	})
	t.Run("owned-not-input", func(t *testing.T) {
		c := retainedCheckpointFixture(t, compactSnapshotFixture(t))
		member := retainedCheckpointFromCase(t, c)
		saved := bytes.Clone(member.encoding.raw)
		for i := range c.snapshot {
			c.snapshot[i] = 'x'
		}
		if !bytes.Equal(saved, member.encoding.raw) {
			t.Fatal("retained encoding borrows input")
		}
		fresh := retainedCheckpointFromCase(t, retainedCheckpointFixture(t, compactSnapshotFixture(t)))
		if member.encoding.definitions == fresh.encoding.definitions || len(saved) > 0 && &member.encoding.raw[0] == &fresh.encoding.raw[0] {
			t.Fatal("encoding crossed independent reads")
		}
	})
}

func TestNativeSnapshotEncodingDecoderPartialState(t *testing.T) {
	c := retainedCheckpointFixture(t, compactSnapshotFixture(t))
	for i, raw := range [][]byte{c.snapshot, append(c.snapshot[:len(c.snapshot):len(c.snapshot)], ' '), appendCheckpointField(c.snapshot, `"unknown":true`), appendCheckpointField(c.snapshot, `"definitions":null`), appendCheckpointField(c.snapshot, `"version":3`), []byte(`{"version":2,"definitions":null}`), []byte(`{"version":2,"definitions":{`)} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			oldRun, oldSnap, oldErr := originalRetainedCheckpoint873(c.record, raw, c.generation, c.owner, true)
			var member *nativePlanRetainedCheckpoint
			run, snap, err := decodeNativePlanCheckpointRetained(c.record, raw, c.generation, c.owner, true, &member)
			snapshotDispatchErrors(t, oldErr, err)
			if !reflect.DeepEqual(oldRun, run) || !reflect.DeepEqual(oldSnap, snap) {
				t.Fatal("partial result differs")
			}
			if err != nil && member != nil {
				t.Fatal("failed decode retained encoding")
			}
		})
	}
}
