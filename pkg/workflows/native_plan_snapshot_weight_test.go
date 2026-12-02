package workflows

import (
	"encoding"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

type snapshotPointerJSONTrap struct{ calls *int }

func (v *snapshotPointerJSONTrap) MarshalJSON() ([]byte, error) {
	*v.calls++
	return []byte(`"unexpected"`), nil
}

type snapshotPointerTextTrap struct{ calls *int }

func (v *snapshotPointerTextTrap) MarshalText() ([]byte, error) {
	*v.calls++
	return []byte("unexpected"), nil
}

func TestNativeSnapshotWeightCompatibility(t *testing.T) {
	calls := 0
	type byteAlias []byte
	raw := json.RawMessage(`{"exact":9007199254740993}`)
	native := AssetBundle{nativePlanAssets: &nativePlanAssetView{}}
	var cycle any
	cycle = &cycle
	cases := []struct {
		name     string
		value    reflect.Value
		accepted bool
	}{
		{"invalid", reflect.Value{}, true},
		{"unexported", reflect.ValueOf(struct{ hidden string }{"abc"}).Field(0), true},
		{"nil-interface", reflect.ValueOf(&struct{ Value any }{}).Elem().Field(0), true},
		{"nil-pointer", reflect.ValueOf((*string)(nil)), true},
		{"string", reflect.ValueOf("a\n<"), true},
		{"ordinary-json", reflect.ValueOf(map[string]any{"value": []any{json.Number("9007199254740993"), true, nil}}), true},
		{"raw-json", reflect.ValueOf(raw), true},
		{"raw-json-pointer", reflect.ValueOf(&raw), false},
		{"bytes", reflect.ValueOf([]byte{0, 255}), true},
		{"byte-alias", reflect.ValueOf(byteAlias{0, 255}), true},
		{"byte-array", reflect.ValueOf([2]byte{0, 255}), true},
		{"bundle", reflect.ValueOf(AssetBundle{}), true},
		{"bundle-pointer", reflect.ValueOf(&AssetBundle{}), true},
		{"nil-bundle-pointer", reflect.ValueOf((*AssetBundle)(nil)), true},
		{"native-bundle", reflect.ValueOf(native), false},
		{"native-bundle-pointer", reflect.ValueOf(&native), false},
		{"json-value", reflect.ValueOf(checkpointJSONEncoderTrap{calls: &calls}), false},
		{"json-value-pointer", reflect.ValueOf(&checkpointJSONEncoderTrap{calls: &calls}), false},
		{"text-value", reflect.ValueOf(checkpointTextEncoderTrap{calls: &calls}), false},
		{"text-value-pointer", reflect.ValueOf(&checkpointTextEncoderTrap{calls: &calls}), false},
		{"json-pointer-method-value", reflect.ValueOf(snapshotPointerJSONTrap{calls: &calls}), true},
		{"json-pointer-method-pointer", reflect.ValueOf(&snapshotPointerJSONTrap{calls: &calls}), false},
		{"text-pointer-method-value", reflect.ValueOf(snapshotPointerTextTrap{calls: &calls}), true},
		{"text-pointer-method-pointer", reflect.ValueOf(&snapshotPointerTextTrap{calls: &calls}), false},
		{"nil-json-pointer", reflect.ValueOf((*snapshotPointerJSONTrap)(nil)), false},
		{"nil-text-pointer", reflect.ValueOf((*snapshotPointerTextTrap)(nil)), false},
		{"cycle", reflect.ValueOf(cycle), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			remaining := int64(maxNativeSnapshotBytes)
			if got := nativeSnapshotWeight(tc.value, &remaining, 0); got != tc.accepted {
				t.Fatalf("accepted = %v, want %v", got, tc.accepted)
			}
			for _, depth := range []int{0, 128, 129} {
				for _, allowance := range []int64{0, 31, 32, 49, 50, 64, 256, maxNativeSnapshotBytes} {
					oldRemaining, remaining := allowance, allowance
					oldOK := originalSnapshotWeight553(tc.value, &oldRemaining, depth)
					ok := nativeSnapshotWeight(tc.value, &remaining, depth)
					if oldOK != ok || oldRemaining != remaining {
						t.Fatalf("depth %d allowance %d: original (%v, %d), current (%v, %d)", depth, allowance, oldOK, oldRemaining, ok, remaining)
					}
				}
			}
			if calls != 0 {
				t.Fatalf("custom encoder called %d times", calls)
			}
		})
	}
}

func BenchmarkNativeSnapshotWeight(b *testing.B) {
	snapshot := compactSnapshotFixture(b)
	definitions, err := compactNativeDefinitions(b.Context(), snapshot.Definitions)
	if err != nil {
		b.Fatal(err)
	}
	cases := []struct {
		name  string
		value any
	}{
		{"compact-definitions", definitions},
		{"ordinary-json", map[string]any{"input": strings.Repeat("escaped\ntext", 128), "items": []any{true, json.Number("9007199254740993"), map[string]any{"bytes": []byte("payload"), "raw": json.RawMessage(`{"ok":true}`)}}}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			value := reflect.ValueOf(tc.value)
			b.ReportAllocs()
			for b.Loop() {
				remaining := int64(maxNativeSnapshotBytes)
				if !nativeSnapshotWeight(value, &remaining, 0) {
					b.Fatal("fixture rejected")
				}
			}
		})
	}
}

// Frozen from 553867f1fbbe9ec59011ea09bc7d6792dd4ef151, including recursive
// calls: the compatibility oracle must not delegate traversal to current code.
func originalSnapshotWeight553(v reflect.Value, remaining *int64, depth int) bool {
	if !v.IsValid() {
		return true
	}
	if depth > 128 || *remaining < 32 {
		return false
	}
	*remaining -= 32
	if v.CanInterface() {
		_, bundleValue := v.Interface().(AssetBundle)
		_, bundlePointer := v.Interface().(*AssetBundle)

		if value, ok := v.Interface().(AssetBundle); ok && value.nativePlanAssets != nil {
			return false
		}
		if value, ok := v.Interface().(*AssetBundle); ok && value != nil && value.nativePlanAssets != nil {
			return false
		}
		if _, ok := v.Interface().(json.RawMessage); !ok && !bundleValue && !bundlePointer {
			if _, custom := v.Interface().(json.Marshaler); custom {
				return false
			}
			if _, custom := v.Interface().(encoding.TextMarshaler); custom {
				return false
			}
		}
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			return originalSnapshotWeight553(v.Elem(), remaining, depth+1)
		}
	case reflect.String:
		n := int64(v.Len()) * 6
		if n > *remaining {
			return false
		}
		*remaining -= n
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath == "" && !originalSnapshotWeight553(v.Field(i), remaining, depth+1) {
				return false
			}
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			if !originalSnapshotWeight553(iter.Key(), remaining, depth+1) || !originalSnapshotWeight553(iter.Value(), remaining, depth+1) {
				return false
			}
		}
	case reflect.Array, reflect.Slice:
		// Raw JSON and byte slices are encoded bytes, not one scalar per byte.
		if v.Type().Elem().Kind() == reflect.Uint8 {
			n := int64(v.Len()) * 6
			if n > *remaining {
				return false
			}
			*remaining -= n
			return true
		}
		for i := 0; i < v.Len(); i++ {
			if !originalSnapshotWeight553(v.Index(i), remaining, depth+1) {
				return false
			}
		}
	}
	return true
}
