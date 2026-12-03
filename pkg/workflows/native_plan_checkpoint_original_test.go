package workflows

// Frozen pre-change checkpoint and snapshot decoders provide the independent
// compatibility oracle for this bounded optimization. Keep this test-only copy
// unchanged when changing production decoding behavior.
import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
)

type originalSnapshot295 Snapshot

// Frozen from ae7031210b8886be6bab54ab059f08291c6c548f, alongside the decoder.
func (s originalSnapshot295) MarshalJSON() ([]byte, error) {
	if s.Version != nativePlanSnapshotVersion {
		return json.Marshal(snapshotJSON(s))
	}
	defs, err := compactNativeDefinitions(context.Background(), s.Definitions)
	if err != nil {
		return nil, err
	}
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

func (s *originalSnapshot295) UnmarshalJSON(raw []byte) error {
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return err
	}
	if header.Version != nativePlanSnapshotVersion {
		return decodeJSONWithNumbers(raw, (*snapshotJSON)(s))
	}
	if len(raw) > maxNativeSnapshotBytes {
		return nativeSnapshotLimit()
	}
	var wire struct {
		snapshotJSON
		Definitions *nativeSnapshotDefinitions `json:"definitions"`
	}
	if err := nativePlanStrictJSONDepth(raw, &wire, 128); err != nil {
		return err
	}
	defs, err := wire.Definitions.hydrate()
	if err != nil {
		return err
	}
	*s = originalSnapshot295(wire.snapshotJSON)
	s.Definitions = defs
	return nil
}

func originalCheckpointDecode295(b, p []byte, generation int64, owner string, inspectBound bool) (*Run, Snapshot, error) {
	var snap originalSnapshot295
	r := Run{Generation: generation, Owner: owner}
	if err := decodeRunRecord(b, &r); err != nil {
		return nil, Snapshot(snap), err
	}
	if err := decodeJSONWithNumbers(p, &snap); err != nil {
		return nil, Snapshot(snap), err
	}
	if originalNativePlanJSONField(b, "native_plan_owner") || originalNativePlanJSONField(b, "native_plan_sha") || originalNativePlanJSONField(p, "native_plan") || snap.Version == nativePlanSnapshotVersion {
		retained := nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(r)}
		if !originalNativePlanJSONField(b, "native_plan_owner") || nativePlanStrictJSON(b, &retained) != nil || nativePlanStrictJSONDepth(p, &snap, 128) != nil || r.NativePlanSHA == "" || snap.NativePlan == nil {
			return nil, Snapshot(snap), nativePlanInvalid()
		}
		r = Run(retained.nativePlanRunJSON)
		r.Owner = retained.Owner
		canonicalRun, runErr := marshalRunRecord(&r)
		canonicalSnapshot, snapErr := json.Marshal(snap)
		if runErr != nil || snapErr != nil || !bytes.Equal(b, canonicalRun) || !bytes.Equal(p, canonicalSnapshot) {
			return nil, Snapshot(snap), nativePlanInvalid()
		}
	}
	if snap.NativePlan != nil && (r.Generation != generation || r.Owner != owner || r.OriginID != nativeString(snap.Metadata, "origin_run_id")) {
		return nil, Snapshot(snap), nativePlanInvalid()
	}
	r.OriginID = nativeString(snap.Metadata, "origin_run_id")
	if r.Version > 1 {
		return nil, Snapshot(snap), fmt.Errorf("unsupported result version %d", r.Version)
	}
	if err := nativePlanMarkers(&r, Snapshot(snap)); err != nil {
		return nil, Snapshot(snap), err
	}
	if snap.NativePlan != nil && !inspectBound {
		return nil, Snapshot(snap), fmt.Errorf("native_plan_execution_disabled")
	}
	if snap.Version != 1 && snap.Version != nativePlanSnapshotVersion {
		return nil, Snapshot(snap), fmt.Errorf("unsupported snapshot version %d", snap.Version)
	}
	return &r, Snapshot(snap), nil
}
