package workflows

// Frozen verbatim from 8eca9a0c3bd5e1ebee62c2e0220adc3504f49fe4,
// except these names and their references in this file:
// decodeJSONWithNumbers -> originalSnapshotDispatchNumbers8eca
// nativeCheckpointSnapshotDecoder -> originalSnapshotDispatchDecoder8eca
// decodeNativePlanCheckpoint -> originalSnapshotDispatchCheckpoint8eca
// The snapshot callback graph, record codec, strict validators, hydration,
// canonical checks and read sites are unchanged by the dispatch optimization.
// This oracle must always use its frozen stream helper, never the new dispatch.
import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

func originalSnapshotDispatchNumbers8eca(data []byte, value any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

type originalSnapshotDispatchDecoder8eca struct {
	snapshot *Snapshot
	raw      []byte
	strict   *nativeSnapshotStrictWire
}

func (d *originalSnapshotDispatchDecoder8eca) UnmarshalJSON(raw []byte) error {
	d.strict = nil
	strict, err := d.snapshot.unmarshalJSON(raw)
	if err == nil && strict.matches(d.raw) {
		// encoding/json may reuse its callback buffer when the outer decoder
		// checks for trailing values. Keep only the matching owned input.
		strict.raw = d.raw
		d.strict = strict
	}
	return err
}

func originalSnapshotDispatchCheckpoint8eca(b, p []byte, generation int64, owner string, inspectBound bool) (*Run, Snapshot, error) {
	var snap Snapshot
	r := Run{Generation: generation, Owner: owner}
	hasOwner, err := decodeRunRecordWithOwnerMarker(b, &r)
	if err != nil {
		return nil, snap, err
	}
	decoded := originalSnapshotDispatchDecoder8eca{snapshot: &snap, raw: p}
	if err := originalSnapshotDispatchNumbers8eca(p, &decoded); err != nil {
		return nil, snap, err
	}
	// The initial decoder inspected these same owned bytes. Reuse only its
	// marker presence within this call; every fresh checkpoint classifies anew.
	if hasOwner || nativePlanJSONField(b, "native_plan_sha") || nativePlanJSONField(p, "native_plan") || snap.Version == nativePlanSnapshotVersion {
		retained := nativePlanRunRecord{nativePlanRunJSON: nativePlanRunJSON(r)}
		if !hasOwner || nativePlanStrictJSON(b, &retained) != nil || (!decoded.strict.matches(p) && nativePlanStrictJSONDepth(p, &snap, 128) != nil) || r.NativePlanSHA == "" || snap.NativePlan == nil {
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
