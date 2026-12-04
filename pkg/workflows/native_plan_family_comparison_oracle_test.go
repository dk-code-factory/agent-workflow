package workflows

// Frozen actual873/C bodies; only function names/signature receiver placement changed.
import (
	"encoding/json"
	"reflect"
)

func originalFamilyComparison873(left, right any) bool {
	// Direct Go contracts can contain typed collections and custom JSON values.
	var normalized [2]any
	for index, value := range []any{left, right} {
		data, err := json.Marshal(value)
		if err != nil {
			return false
		}
		if err := decodeJSONWithNumbers(data, &normalized[index]); err != nil {
			return false
		}
	}
	return normalizedSchemaValuesEqual(normalized[0], normalized[1])
}

func originalFamilyMarshal873(s Snapshot, defs *nativeSnapshotDefinitions) ([]byte, error) {
	alias := snapshotJSON(s)
	alias.Definitions = nil
	remaining := int64(maxNativeSnapshotBytes)
	// Inspect the promoted envelope directly: reflection skips the private
	// embedded alias, while encoding/json includes its exported fields.
	if !nativeSnapshotWeight(reflect.ValueOf(alias), &remaining, 0) || !nativeSnapshotWeight(reflect.ValueOf(defs), &remaining, 0) {
		return nil, nativeSnapshotLimit()
	}
	wire := struct {
		snapshotJSON
		Definitions *nativeSnapshotDefinitions `json:"definitions"`
	}{alias, defs}
	return json.Marshal(wire)
}
