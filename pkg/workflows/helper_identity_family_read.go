package workflows

import (
	"context"
	"encoding/json"
)

// These observations belong to one identity request. They contain no mutable
// workflow/input graph and are never installed on the store or a verifier.
// The caller receives them only after the complete family pass succeeds.
type helperIdentityCheckpoint struct {
	run      Run
	snapshot Snapshot
}

type helperIdentityFamilyRead struct {
	origin  string
	wanted  map[string]bool
	members map[string]*helperIdentityCheckpoint
}

func (v *helperIdentityFamilyRead) observe(run Run, snap Snapshot) error {
	if !v.wanted[run.ID] {
		return nil
	}
	if v.members[run.ID] != nil || run.OriginID != v.origin || snap.NativePlan == nil {
		return nativePlanInvalid()
	}
	// Copy before an arbitrary verifier can see or mutate the snapshot. Only
	// the root's existing dispatcher projection needs package/hash fields.
	// NativePlan's identity is copied as a scalar, never a bundle/graph alias.
	observation := &helperIdentityCheckpoint{run: Run{ID: run.ID, OriginID: run.OriginID,
		WorkflowRef: run.WorkflowRef, NativePlanSHA: run.NativePlanSHA, Status: run.Status}}
	if run.ID == v.origin {
		raw, err := json.Marshal(Snapshot{Package: snap.Package, Hashes: snap.Hashes, RequestID: snap.RequestID})
		if err != nil || json.Unmarshal(raw, &observation.snapshot) != nil {
			return nativePlanInvalid()
		}
	}
	observation.snapshot.NativePlan = &NativePlanBinding{SHA256: snap.NativePlan.SHA256}
	v.members[run.ID] = observation
	return nil
}

func (s *SQLiteStore) loadHelperIdentityFamily(ctx context.Context, original, active string) (map[string]*helperIdentityCheckpoint, error) {
	var origin string
	if err := s.db.QueryRowContext(ctx, "SELECT origin_id FROM runs WHERE id=?", original).Scan(&origin); err != nil {
		return nil, err
	}
	if origin == "" {
		return nil, nativePlanInvalid()
	}
	view := &helperIdentityFamilyRead{origin: origin, wanted: map[string]bool{original: true, active: true, origin: true},
		members: map[string]*helperIdentityCheckpoint{}}
	if err := s.verifyNativePlan(ctx, original, s.nativePlanVerifier(), view); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for id := range view.wanted {
		if view.members[id] == nil || view.members[id].run.ID != id {
			return nil, nativePlanInvalid()
		}
	}
	return view.members, nil
}
