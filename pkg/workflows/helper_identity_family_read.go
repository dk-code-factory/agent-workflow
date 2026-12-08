package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Only checkpoint bytes advanced while their original physical fences remained
// identical. A bounded typed wait may discard the whole observation and verify
// anew. Owner, membership, admission and verification errors never use this tag.
var errHelperObservationAdvanced = errors.New("helper family changed during identity observation")

// A captured child was admitted during this private observation. This tag only
// permits a bounded caller to discard the entire view and verify it afresh.
// Every prior physical row and the active execution fences must still agree.
var errHelperFamilyExtended = errors.New("helper family extended during identity observation")

// These observations belong to one identity request. They contain no mutable
// workflow/input graph and are never installed on the store or a verifier.
// The caller receives them only after the complete family pass succeeds.
type helperIdentityCheckpoint struct {
	run      Run
	snapshot Snapshot
}

type helperIdentityFamilyRead struct {
	origin   string
	wanted   map[string]bool
	members  map[string]*helperIdentityCheckpoint
	rows     map[string]nativePlanFamilyCheckpoint
	bytes    int
	required *nativePlanRequiredFamily
}

// Keep only private SQL bytes, never a verifier's mutable Snapshot. Every row
// is checked again in the final fence transaction; no observation survives RPC.
func (v *helperIdentityFamilyRead) retain(id string, record, snapshot []byte, generation int64, owner, origin string) error {
	if v == nil || origin != v.origin || v.rows[id].record != nil || len(v.rows) >= MaxHelperFiles || len(record) > maxNativePlanFamilyCheckpointBytes-v.bytes || len(snapshot) > maxNativePlanFamilyCheckpointBytes-v.bytes-len(record) {
		return nativePlanInvalid()
	}
	if v.rows == nil {
		v.rows = map[string]nativePlanFamilyCheckpoint{}
	}
	v.rows[id] = nativePlanFamilyCheckpoint{record: record, snapshot: snapshot, generation: generation, owner: owner, origin: origin}
	v.bytes += len(record) + len(snapshot)
	return nil
}

func (v *helperIdentityFamilyRead) checkRows(ctx context.Context, tx *sql.Tx) error {
	if v == nil || len(v.rows) == 0 {
		return nativePlanInvalid()
	}
	query := "SELECT id,record,snapshot,generation,owner,origin_id FROM runs WHERE id=? OR origin_id=?"
	arguments := []any{v.origin, v.origin}
	if v.required != nil {
		query, arguments = v.required.rowQuery()
	}
	rows, err := tx.QueryContext(ctx, query, arguments...)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	advanced := false
	seen := map[string]bool{}
	added := map[string]nativePlanFamilyCheckpoint{}
	total := v.bytes
	for rows.Next() {
		var id, owner, origin string
		var record, snapshot []byte
		var generation int64
		if err := rows.Scan(&id, &record, &snapshot, &generation, &owner, &origin); err != nil {
			return err
		}
		prior, ok := v.rows[id]
		if !ok {
			if len(v.rows)+len(added) >= MaxHelperFiles || len(record) > maxNativePlanFamilyCheckpointBytes-total || len(snapshot) > maxNativePlanFamilyCheckpointBytes-total-len(record) {
				return nativePlanInvalid()
			}
			total += len(record) + len(snapshot)
			added[id] = nativePlanFamilyCheckpoint{record: bytes.Clone(record), snapshot: bytes.Clone(snapshot), generation: generation, owner: owner, origin: origin}
		} else if prior.generation != generation || prior.owner != owner || prior.origin != origin {
			return fmt.Errorf("helper family changed during identity observation")
		} else if !bytes.Equal(prior.record, record) || !bytes.Equal(prior.snapshot, snapshot) {
			advanced = true
		}
		count++
		seen[id] = true
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(v.rows)+len(added) {
		return fmt.Errorf("helper family membership changed during identity observation")
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := v.required.checkFinal(ctx, tx, seen); err != nil {
		return err
	}
	if len(added) > 0 {
		// A new member is never itself evidence for this read. Validate only its
		// captured ancestry before discarding, then repeat the complete installed
		// proof. Replacements and missing/changed prior physical rows stay hard.
		valid, err := publicWorkflowNewChildRows(ctx, tx, v, added)
		if err != nil {
			return err
		}
		if !valid {
			return nativePlanInvalid()
		}
		f, owned := ctx.Value(fenceKey{}).(executionFence)
		if !owned || f.owner == "" {
			return fmt.Errorf("current-run identity requires execution ownership")
		}
		if err := checkFence(ctx, tx); err != nil {
			return err
		}
		var finalizing bool
		if err := tx.QueryRowContext(ctx, "SELECT finalizing FROM executions WHERE run_id=? AND generation=?", f.id, f.generation).Scan(&finalizing); err != nil {
			return err
		}
		if finalizing {
			return fmt.Errorf("current-run identity owner is finalizing")
		}
		if err := checkEffectAdmission(ctx, tx, f.id); err != nil {
			return err
		}
		return errHelperFamilyExtended
	}
	if advanced {
		return errHelperObservationAdvanced
	}
	return rows.Close()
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
	view, err := s.newHelperIdentityFamily(ctx, original, active)
	if err != nil {
		return nil, err
	}
	if err := s.verifyNativePlan(ctx, original, s.nativePlanVerifier(), view); err != nil {
		return nil, err
	}
	if err := view.complete(ctx); err != nil {
		return nil, err
	}
	return view.members, nil
}

func (s *SQLiteStore) newHelperIdentityFamily(ctx context.Context, original, active string) (*helperIdentityFamilyRead, error) {
	var origin string
	if err := s.db.QueryRowContext(ctx, "SELECT origin_id FROM runs WHERE id=?", original).Scan(&origin); err != nil {
		return nil, err
	}
	if origin == "" {
		return nil, nativePlanInvalid()
	}
	view := &helperIdentityFamilyRead{origin: origin, wanted: map[string]bool{original: true, active: true, origin: true},
		members: map[string]*helperIdentityCheckpoint{}}
	return view, nil
}

func (view *helperIdentityFamilyRead) complete(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for id := range view.wanted {
		if view.members[id] == nil || view.members[id].run.ID != id {
			return nativePlanInvalid()
		}
	}
	return nil
}
