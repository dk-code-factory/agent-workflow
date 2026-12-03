package workflows

import (
	"bytes"
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"
)

// A nil interface's static method set must not be mistaken for an encoder.
// A nonnil interface must use its dynamic method set, including typed nils.
func TestNativeSnapshotWeightInterfaceMetadata(t *testing.T) {
	calls := 0
	values := []any{
		&struct {
			JSON json.Marshaler
			Text encoding.TextMarshaler
		}{},
		&struct{ JSON json.Marshaler }{JSON: (*snapshotPointerJSONTrap)(nil)},
		&struct{ Text encoding.TextMarshaler }{Text: (*snapshotPointerTextTrap)(nil)},
		&struct{ Value any }{Value: checkpointJSONEncoderTrap{calls: &calls}},
		&struct{ Value any }{Value: &AssetBundle{nativePlanAssets: &nativePlanAssetView{}}},
		&struct{ hidden any }{hidden: checkpointJSONEncoderTrap{calls: &calls}},
	}
	for i, value := range values {
		for _, allowance := range []int64{0, 31, 32, 64, 128, 1024, maxNativeSnapshotBytes} {
			for _, depth := range []int{0, 127, 128, 129} {
				oldRemaining, remaining := allowance, allowance
				oldOK := originalSnapshotWeight553(reflect.ValueOf(value), &oldRemaining, depth)
				ok := nativeSnapshotWeight(reflect.ValueOf(value), &remaining, depth)
				if oldOK != ok || oldRemaining != remaining {
					t.Fatalf("case %d depth %d allowance %d: original (%v,%d), current (%v,%d)", i, depth, allowance, oldOK, oldRemaining, ok, remaining)
				}
			}
		}
	}
	if calls != 0 {
		t.Fatal("custom encoder invoked", calls)
	}
}

func TestNativeSnapshotTypeMetadataBoundedAndConcurrent(t *testing.T) {
	var cache nativeSnapshotTypeCache
	var workers sync.WaitGroup
	for n := range 300 {
		workers.Go(func() {
			typ := reflect.StructOf([]reflect.StructField{{Name: fmt.Sprintf("Field%d", n), Type: reflect.TypeFor[string]()}})
			for range 2 {
				metadata := cache.metadata(typ)
				if metadata.encoder || !reflect.DeepEqual(metadata.fields, []int{0}) {
					t.Error("dynamic type metadata changed")
				}
			}
		})
	}
	workers.Wait()
	cache.mu.Lock()
	count := cache.count
	cache.mu.Unlock()
	actual := 0
	cache.Range(func(_, _ any) bool { actual++; return true })
	if count > 256 || actual != count {
		t.Fatalf("type metadata retention: count %d entries %d", count, actual)
	}
}

func TestCheckpointCanonicalTablesMatchFreshMarshal(t *testing.T) {
	for _, c := range checkpointDecoderCases(t) {
		if c.snapshot[0] != '{' {
			t.Fatal("fixture")
		}
		var snap Snapshot
		decoded := nativeCheckpointSnapshotDecoder{snapshot: &snap, raw: c.snapshot}
		if err := decodeJSONWithNumbers(c.snapshot, &decoded); err != nil {
			t.Fatal(err)
		}
		if snap.Version != nativePlanSnapshotVersion {
			continue
		}
		if !decoded.strict.matches(c.snapshot) || decoded.strict.canonical == nil {
			t.Fatal("missing read-local canonical tables")
		}
		original, err := originalSnapshot295(snap).MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		current, err := snap.marshalNativeJSON(decoded.strict.canonical)
		if err != nil || !bytes.Equal(original, current) || !bytes.Equal(c.snapshot, current) {
			t.Fatal("canonical bytes changed", c.name, err)
		}
		// Public encoding cannot reuse the earlier decoded graph's tables: its
		// mutable controls may have changed after the checkpoint call returned.
		job := snap.Definitions["workflows/main.yml"].Jobs["review"]
		job.Steps[0].Definition.Model = "changed-after-decode"
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		var restored Snapshot
		if err := decodeJSONWithNumbers(raw, &restored); err != nil {
			t.Fatal(err)
		}
		if restored.Definitions["workflows/main.yml"].Jobs["review"].Steps[0].Definition.Model != "changed-after-decode" {
			t.Fatal("public marshal reused stale canonical state")
		}
	}
}

func TestCheckpointCanonicalEnvelopeRefusalsRemainFresh(t *testing.T) {
	for _, kind := range []string{"json-encoder", "text-encoder", "cycle", "native-assets", "deep", "exact-json"} {
		t.Run(kind, func(t *testing.T) {
			snap := compactSnapshotFixture(t)
			defs, err := compactNativeDefinitions(t.Context(), snap.Definitions)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			var value any
			switch kind {
			case "json-encoder":
				value = checkpointJSONEncoderTrap{calls: &calls}
			case "text-encoder":
				value = checkpointTextEncoderTrap{calls: &calls}
			case "cycle":
				value = &value
			case "native-assets":
				value = &AssetBundle{nativePlanAssets: &nativePlanAssetView{}}
			case "deep":
				value = "leaf"
				for range 130 {
					value = []any{value}
				}
			case "exact-json":
				value = map[string]any{"exact": json.Number("9007199254740993"), "escaped": "<>&\u2028\n"}
			}
			snap.Metadata["fresh"] = value
			oldRaw, oldErr := originalSnapshot295(snap).MarshalJSON()
			raw, err := snap.marshalNativeJSON(defs)
			if !reflect.DeepEqual(oldErr, err) || !bytes.Equal(oldRaw, raw) {
				t.Fatalf("boundary changed: old %v current %v", oldErr, err)
			}
			if calls != 0 {
				t.Fatal("custom encoder invoked")
			}
			if kind != "exact-json" && err == nil {
				t.Fatal("invalid envelope accepted")
			}
		})
	}
}
