package workflows

import (
	"encoding/json"
	"reflect"
	"testing"
)

type snapshotWeightMethodlessString string
type snapshotWeightMethodlessNumber int64
type snapshotWeightMethodlessBytes []byte
type snapshotWeightMethodlessArray [2]string
type snapshotWeightMethodlessSlice []string
type snapshotWeightMethodlessMap map[string]any
type snapshotWeightMethodlessStruct struct {
	Text   snapshotWeightMethodlessString
	Values snapshotWeightMethodlessSlice
	hidden string
}
type snapshotWeightNonEncoderString string

func (snapshotWeightNonEncoderString) Observe() { panic("weight invoked a method") }

type snapshotWeightNonEncoderStruct struct{ Value string }

func (snapshotWeightNonEncoderStruct) Observe() { panic("weight invoked a method") }

type snapshotWeightNonEncoderPointer struct{ Value string }

func (*snapshotWeightNonEncoderPointer) Observe() { panic("weight invoked a method") }

func TestNativeSnapshotWeightMethodlessTypesMatch263(t *testing.T) {
	value := snapshotWeightMethodlessStruct{Text: "<>&", Values: snapshotWeightMethodlessSlice{"one", "two"}, hidden: "not visited"}
	methodPointer := snapshotWeightNonEncoderPointer{Value: "pointer"}
	calls := 0
	cases := []struct {
		name  string
		value reflect.Value
	}{
		{"named-string", reflect.ValueOf(snapshotWeightMethodlessString("<>&"))},
		{"named-number", reflect.ValueOf(snapshotWeightMethodlessNumber(42))},
		{"named-bytes", reflect.ValueOf(snapshotWeightMethodlessBytes{0, 255})},
		{"named-array", reflect.ValueOf(snapshotWeightMethodlessArray{"one", "two"})},
		{"named-slice", reflect.ValueOf(snapshotWeightMethodlessSlice{"one", "two"})},
		{"named-struct", reflect.ValueOf(value)},
		{"named-struct-pointer", reflect.ValueOf(&value)},
		{"nil-named-struct-pointer", reflect.ValueOf((*snapshotWeightMethodlessStruct)(nil))},
		{"method-bearing-string", reflect.ValueOf(snapshotWeightNonEncoderString("<>&"))},
		{"method-bearing-struct", reflect.ValueOf(snapshotWeightNonEncoderStruct{Value: "value"})},
		{"pointer-method-value", reflect.ValueOf(methodPointer)},
		{"pointer-method-pointer", reflect.ValueOf(&methodPointer)},
		{"nil-method-bearing-pointer", reflect.ValueOf((*snapshotWeightNonEncoderPointer)(nil))},
		{"dynamic-methodless", reflect.ValueOf(&struct{ Value any }{value}).Elem().Field(0)},
		{"dynamic-non-encoder", reflect.ValueOf(&struct{ Value any }{&methodPointer}).Elem().Field(0)},
		{"dynamic-encoder", reflect.ValueOf(&struct{ Value any }{checkpointJSONEncoderTrap{calls: &calls}}).Elem().Field(0)},
		{"dynamic-typed-nil-encoder", reflect.ValueOf(&struct{ Value json.Marshaler }{(*snapshotPointerJSONTrap)(nil)}).Elem().Field(0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, depth := range []int{0, 127, 128, 129} {
				for _, allowance := range []int64{0, 31, 32, 49, 50, 64, 96, 127, 128, 256, 1024, maxNativeSnapshotBytes} {
					wantRemaining, gotRemaining := allowance, allowance
					want := snapshotWeight263(tc.value, &wantRemaining, depth)
					got := nativeSnapshotWeight(tc.value, &gotRemaining, depth)
					if got != want || gotRemaining != wantRemaining {
						t.Fatalf("depth %d allowance %d: frozen263 (%v,%d), current (%v,%d)", depth, allowance, want, wantRemaining, got, gotRemaining)
					}
				}
			}
		})
	}
	// Complete map walks have an exact total even though key iteration order
	// can change the remaining allowance of a rejected partial walk.
	for _, value := range []any{
		snapshotWeightMethodlessMap{"text": snapshotWeightMethodlessString("one"), "items": snapshotWeightMethodlessSlice{"two"}},
		map[string]any{"value": snapshotWeightNonEncoderStruct{Value: "three"}},
	} {
		wantRemaining, gotRemaining := int64(maxNativeSnapshotBytes), int64(maxNativeSnapshotBytes)
		want := snapshotWeight263(reflect.ValueOf(value), &wantRemaining, 0)
		got := nativeSnapshotWeight(reflect.ValueOf(value), &gotRemaining, 0)
		if !want || !got || wantRemaining != gotRemaining {
			t.Fatalf("complete map weight differs: frozen263 (%v,%d), current (%v,%d)", want, wantRemaining, got, gotRemaining)
		}
	}
	if calls != 0 {
		t.Fatalf("weight invoked encoder %d times", calls)
	}
}

// Frozen from actual26391f07cda61f0a3e3be6baf7f9df260fdc9c76, with only the
// function and recursive call names changed. Shared immutable type metadata
// construction is unchanged; the oracle retains every original lookup.
func snapshotWeight263(v reflect.Value, remaining *int64, depth int) bool {
	if !v.IsValid() {
		return true
	}
	if depth > 128 || *remaining < 32 {
		return false
	}
	*remaining -= 32
	if v.CanInterface() && !(v.Kind() == reflect.Interface && v.IsNil()) {
		// Interface assertions inspect the dynamic type, including a typed nil
		// pointer. Use that same type without copying ordinary struct values.
		t := v.Type()
		if v.Kind() == reflect.Interface && !v.IsNil() {
			t = v.Elem().Type()
		}
		switch t {
		case reflect.TypeFor[AssetBundle]():
			if v.Interface().(AssetBundle).nativePlanAssets != nil {
				return false
			}
		case reflect.TypeFor[*AssetBundle]():
			if value := v.Interface().(*AssetBundle); value != nil && value.nativePlanAssets != nil {
				return false
			}
		case reflect.TypeFor[json.RawMessage]():
		default:
			if nativeSnapshotTypes.metadata(t).encoder {
				return false
			}
		}
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			return snapshotWeight263(v.Elem(), remaining, depth+1)
		}
	case reflect.String:
		n := int64(v.Len()) * 6
		if n > *remaining {
			return false
		}
		*remaining -= n
	case reflect.Struct:
		for _, i := range nativeSnapshotTypes.metadata(v.Type()).fields {
			if !snapshotWeight263(v.Field(i), remaining, depth+1) {
				return false
			}
		}
	case reflect.Map:
		for iter := v.MapRange(); iter.Next(); {
			if !snapshotWeight263(iter.Key(), remaining, depth+1) || !snapshotWeight263(iter.Value(), remaining, depth+1) {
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
			if !snapshotWeight263(v.Index(i), remaining, depth+1) {
				return false
			}
		}
	}
	return true
}
