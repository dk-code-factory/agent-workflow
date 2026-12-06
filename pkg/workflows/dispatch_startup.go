package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
)

type dispatchStartupRow struct {
	record, snapshot [sha256.Size]byte
	generation       int64
	owner, origin    string
}

type dispatchStartupMember struct {
	run      Run
	snapshot Snapshot
}

type dispatchStartupFamily struct {
	actual        NativePlanVerifier
	rows          map[string]dispatchStartupRow
	members       map[string]dispatchStartupMember
	retainedBytes int
}

// CheckDispatcherAdmissionRecovery validates startup provenance without granting
// execution or recovery authority. Each native family is verified once under
// the installed policy; every projection and asset check still runs, followed
// by a fresh exact-row and complete-membership fence. Nothing survives this call.
func (s *SQLiteStore) CheckDispatcherAdmissionRecovery(ctx context.Context, workspaceDigest string) error {
	if workspaceDigest != "" && (len(workspaceDigest) != 64 || !hexID(workspaceDigest)) {
		return fmt.Errorf("invalid dispatcher recovery workspace identity")
	}
	before, families, err := s.dispatchStartupRows(ctx)
	if err != nil {
		return err
	}
	origins := make([]string, 0, len(families))
	for origin := range families {
		origins = append(origins, origin)
	}
	sort.Strings(origins)
	for _, origin := range origins {
		ids := families[origin]
		view := &dispatchStartupFamily{actual: s.nativePlanVerifier(), rows: map[string]dispatchStartupRow{}, members: map[string]dispatchStartupMember{}}
		for _, id := range ids {
			view.rows[id] = before[id]
		}
		if err = s.verifyNativePlan(ctx, ids[0], view); err != nil {
			return err
		}
		for _, id := range ids {
			member, ok := view.members[id]
			if !ok {
				// Historical ordinary families do not call the native verifier. Keep
				// their original complete Load and dispatcher projection checks.
				run, snap, loadErr := s.Load(ctx, id)
				if loadErr != nil {
					return loadErr
				}
				member = dispatchStartupMember{*run, snap}
			}
			_, sealed := member.snapshot.Hashes[DispatchSnapshotHashKey]
			if sealed || member.snapshot.Package != nil && member.snapshot.Package.Dispatch != nil {
				p, projectionErr := s.dispatchProjection(ctx, &member.run, member.snapshot)
				if projectionErr != nil {
					return projectionErr
				}
				if p.Provenance.WorkspaceDigest != workspaceDigest {
					return fmt.Errorf("retained dispatcher workspace differs")
				}
			}
		}
	}
	after, _, err := s.dispatchStartupRows(ctx)
	if err != nil {
		return err
	}
	if len(before) != len(after) {
		return fmt.Errorf("dispatcher recovery membership changed")
	}
	for id, row := range before {
		if next, ok := after[id]; !ok || next != row {
			return fmt.Errorf("dispatcher recovery checkpoint changed")
		}
	}
	return ctx.Err()
}

func (s *SQLiteStore) dispatchStartupRows(ctx context.Context) (map[string]dispatchStartupRow, map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,record,snapshot,generation,owner,origin_id FROM runs ORDER BY id")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := map[string]dispatchStartupRow{}
	families := map[string][]string{}
	for rows.Next() {
		var id, owner, origin string
		var record, snapshot []byte
		var generation int64
		if err = rows.Scan(&id, &record, &snapshot, &generation, &owner, &origin); err != nil {
			return nil, nil, err
		}
		if err = ctx.Err(); err != nil {
			return nil, nil, err
		}
		// Preserve the original List's complete run-record validation, including
		// ordinary runs, before inspecting any retained family.
		run := Run{Generation: generation, Owner: owner}
		if err = decodeRunRecord(record, &run); err != nil {
			return nil, nil, err
		}
		if run.ID != id {
			return nil, nil, nativePlanInvalid()
		}
		out[id] = dispatchStartupRow{sha256.Sum256(record), sha256.Sum256(snapshot), generation, owner, origin}
		if origin == "" {
			origin = id
		}
		families[origin] = append(families[origin], id)
	}
	return out, families, rows.Err()
}

func (v *dispatchStartupFamily) detached(run Run, snap Snapshot) (dispatchStartupMember, error) {
	expected, ok := v.rows[run.ID]
	if !ok || v.members[run.ID].run.ID != "" {
		return dispatchStartupMember{}, nativePlanInvalid()
	}
	rawRun, err := marshalRunRecord(&run)
	if err != nil {
		return dispatchStartupMember{}, err
	}
	rawSnap, err := json.Marshal(snap)
	if err != nil {
		return dispatchStartupMember{}, err
	}
	if sha256.Sum256(rawRun) != expected.record || sha256.Sum256(rawSnap) != expected.snapshot || run.Generation != expected.generation || run.Owner != expected.owner || run.OriginID != expected.origin {
		return dispatchStartupMember{}, fmt.Errorf("dispatcher recovery checkpoint changed during verification")
	}
	raw, err := json.Marshal(Snapshot{Package: snap.Package, Hashes: snap.Hashes, RequestID: snap.RequestID})
	if err != nil {
		return dispatchStartupMember{}, err
	}
	if len(raw) > maxNativePlanFamilyCheckpointBytes-v.retainedBytes || len(v.members) >= MaxHelperFiles {
		return dispatchStartupMember{}, fmt.Errorf("dispatcher recovery projection exceeds bounds")
	}
	var projection Snapshot
	if err = json.Unmarshal(raw, &projection); err != nil {
		return dispatchStartupMember{}, err
	}
	v.retainedBytes += len(raw)
	return dispatchStartupMember{Run{ID: run.ID, OriginID: run.OriginID, WorkflowRef: run.WorkflowRef, Status: run.Status}, projection}, nil
}

func (v *dispatchStartupFamily) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	return nativePlanInvalid() // The family reader must prepare its original capture first.
}

func (v *dispatchStartupFamily) PrepareNativePlanVerification(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, origin string) (NativePlanVerifier, error) {
	if v.actual == nil {
		return nil, ErrNativePlanExecutionDisabled
	}
	prepared := v.actual
	var err error
	if factory, ok := prepared.(NativePlanVerifierFactory); ok {
		prepared, err = factory.PrepareNativePlanVerification(ctx, c, raw, origin)
		if err != nil {
			return nil, err
		}
	}
	if prepared == nil {
		return nil, nativePlanInvalid()
	}
	legacy := NativePlanVerifierFunc(func(ctx context.Context, actual *NativePlanCapture, engine json.RawMessage, run Run, snap Snapshot) error {
		member, err := v.detached(run, snap)
		if err != nil {
			return err
		}
		if err = prepared.VerifyNativePlan(ctx, actual, engine, run, snap); err != nil {
			return err
		}
		v.members[run.ID] = member
		return nil
	})
	return &preparedRetainedNativePlanVerifier{NativePlanVerifier: legacy, verify: func(ctx context.Context, actual *NativePlanCapture, engine json.RawMessage, checkpoint *nativePlanRetainedCheckpoint) error {
		member, err := v.detached(checkpoint.run, checkpoint.snapshot)
		if err != nil {
			return err
		}
		if err = verifyNativePlanRetained(ctx, prepared, actual, engine, checkpoint.run, checkpoint.snapshot, checkpoint); err != nil {
			return err
		}
		v.members[checkpoint.run.ID] = member
		return nil
	}}, nil
}
