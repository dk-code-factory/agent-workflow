package workflows

// Frozen verbatim from 10ddff075243760b9935ba202c717d448a203ce8, except
// names and references to the other frozen functions in this file. Never route
// these initial run/marker/checkpoint decisions through candidate helpers.
// Snapshot and strict JSON implementations are unchanged by this optimization.
import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

type originalRunMarkerDiscard10dd struct{}

func (*originalRunMarkerDiscard10dd) UnmarshalJSON([]byte) error { return nil }

func originalRunMarker10dd(raw []byte, name string) bool {
	var fields map[string]originalRunMarkerDiscard10dd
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

func originalDecodeRunRecord10dd(raw []byte, run *Run) error {
	if !originalRunMarker10dd(raw, "native_plan_owner") {
		return decodeJSONWithNumbers(raw, run)
	}
	record := nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(*run)}
	if err := decodeJSONWithNumbers(raw, &record); err != nil {
		return err
	}
	*run = Run(record.nativePlanRunJSON)
	run.Owner = record.Owner
	return nil
}

func originalCheckpointDecode10dd(b, p []byte, generation int64, owner string, inspectBound bool) (*Run, Snapshot, error) {
	var snap Snapshot
	r := Run{Generation: generation, Owner: owner}
	if err := originalDecodeRunRecord10dd(b, &r); err != nil {
		return nil, snap, err
	}
	decoded := nativeCheckpointSnapshotDecoder{snapshot: &snap, raw: p}
	if err := decodeJSONWithNumbers(p, &decoded); err != nil {
		return nil, snap, err
	}
	if originalRunMarker10dd(b, "native_plan_owner") || originalRunMarker10dd(b, "native_plan_sha") || originalRunMarker10dd(p, "native_plan") || snap.Version == nativePlanSnapshotVersion {
		retained := nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(r)}
		if !originalRunMarker10dd(b, "native_plan_owner") || nativePlanStrictJSON(b, &retained) != nil || (!decoded.strict.matches(p) && nativePlanStrictJSONDepth(p, &snap, 128) != nil) || r.NativePlanSHA == "" || snap.NativePlan == nil {
			return nil, snap, nativePlanInvalid()
		}
		r = Run(retained.nativePlanRunJSON)
		r.Owner = retained.Owner
		canonicalRun, runErr := marshalRunRecord(&r)
		var canonicalSnapshot []byte
		var snapErr error
		if decoded.strict.matches(p) {
			// Hydration just constructed these exact canonical definitions from
			// this read's graph. No caller can mutate it before this check. Keep
			// the complete envelope/definition allowance and JSON byte comparison;
			// only avoid constructing the same canonical definitions twice.
			canonicalSnapshot, snapErr = snap.marshalNativeJSON(decoded.strict.canonical)
		} else {
			canonicalSnapshot, snapErr = json.Marshal(snap)
		}
		if runErr != nil || snapErr != nil || !bytes.Equal(b, canonicalRun) || !bytes.Equal(p, canonicalSnapshot) {
			return nil, snap, nativePlanInvalid()
		}
	}
	if snap.NativePlan != nil && (r.Generation != generation || r.Owner != owner || r.OriginID != nativeString(snap.Metadata, "origin_run_id")) {
		return nil, snap, nativePlanInvalid()
	}
	r.OriginID = nativeString(snap.Metadata, "origin_run_id")
	if r.Version > 1 {
		return nil, snap, fmt.Errorf("unsupported result version %d", r.Version)
	}
	if err := nativePlanMarkers(&r, snap); err != nil {
		return nil, snap, err
	}
	if snap.NativePlan != nil && !inspectBound {
		return nil, snap, ErrNativePlanExecutionDisabled
	}
	if snap.Version != 1 && snap.Version != nativePlanSnapshotVersion {
		return nil, snap, fmt.Errorf("unsupported snapshot version %d", snap.Version)
	}
	return &r, snap, nil
}
