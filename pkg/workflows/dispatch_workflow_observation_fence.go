package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Public workflow readers bind the original admission, not a running helper's
// physical owner. This tag only discards an observation; it never accepts one.
// Helpers retain their existing strict owner/membership fence.
var errDispatcherWorkflowLifecycleAdvanced = errors.New("original workflow advanced during public observation")

func (v *helperIdentityFamilyRead) checkPublicWorkflowRows(ctx context.Context, tx *sql.Tx) error {
	if v == nil || len(v.rows) == 0 {
		return nativePlanInvalid()
	}
	rows, err := tx.QueryContext(ctx, "SELECT id,record,snapshot,generation,owner,origin_id FROM runs WHERE id=? OR origin_id=?", v.origin, v.origin)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	advanced := false
	claimed := false
	added := map[string]nativePlanFamilyCheckpoint{}
	total := v.bytes
	for rows.Next() {
		var id, owner, origin string
		var record, snapshot []byte
		var generation int64
		if err = rows.Scan(&id, &record, &snapshot, &generation, &owner, &origin); err != nil {
			return err
		}
		prior, ok := v.rows[id]
		if !ok {
			if count >= MaxHelperFiles || len(record) > maxNativePlanFamilyCheckpointBytes-total || len(snapshot) > maxNativePlanFamilyCheckpointBytes-total-len(record) {
				return nativePlanInvalid()
			}
			total += len(record) + len(snapshot)
			added[id] = nativePlanFamilyCheckpoint{record: bytes.Clone(record), snapshot: bytes.Clone(snapshot), generation: generation, owner: owner, origin: origin}
			count++
			if err = ctx.Err(); err != nil {
				return err
			}
			continue
		}
		if prior.origin != origin {
			return fmt.Errorf("helper family changed during identity observation")
		}
		if prior.generation != generation || prior.owner != owner {
			if id != v.origin || !publicWorkflowOriginalOwnerTransition(id, prior, record, snapshot, generation, owner, origin) {
				return fmt.Errorf("helper family changed during identity observation")
			}
			claimed = true
		} else if !bytes.Equal(prior.record, record) || !bytes.Equal(prior.snapshot, snapshot) {
			advanced = true
		}
		count++
		if err = ctx.Err(); err != nil {
			return err
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if count != len(v.rows)+len(added) {
		return fmt.Errorf("helper family membership changed during identity observation")
	}
	if len(added) > 0 {
		if len(v.rows)+len(added) > MaxHelperFiles || !publicWorkflowNewReusableRows(v, added) {
			return nativePlanInvalid()
		}
		claimed = true
	}
	if claimed {
		return errDispatcherWorkflowLifecycleAdvanced
	}
	if advanced {
		return errHelperObservationAdvanced
	}
	return rows.Close()
}

// Claim and normal completion retain the same immutable admitted snapshot and
// SQL generation. Their owner change invalidates this observation, never helper
// authority. Replacement owners, new generations and source changes stay errors.
func publicWorkflowOriginalOwnerTransition(id string, prior nativePlanFamilyCheckpoint, record, snapshot []byte, generation int64, owner, origin string) bool {
	if prior.generation != generation || generation <= 0 || prior.origin != origin || id != origin || !bytes.Equal(prior.snapshot, snapshot) {
		return false
	}
	before, _, err := decodeNativePlanCheckpoint(prior.record, prior.snapshot, prior.generation, prior.owner, true)
	if err != nil || before.ID != id {
		return false
	}
	if prior.owner == "" && owner != "" && before.Status == RunStatusQueued {
		before.Status = RunStatusRunning
		before.Owner = owner
		expected, err := marshalRunRecord(before)
		return err == nil && bytes.Equal(expected, record)
	}
	if prior.owner == "" || owner != "" || before.Status != RunStatusRunning {
		return false
	}
	after, _, err := decodeNativePlanCheckpoint(record, snapshot, generation, owner, true)
	if err != nil || after.ID != before.ID || after.OriginID != before.OriginID || after.WorkflowRef != before.WorkflowRef || after.NativePlanSHA != before.NativePlanSHA || after.Version != before.Version || !after.StartedAt.Equal(before.StartedAt) {
		return false
	}
	// Jobs, attempts, outputs and outcome fields legitimately advance at normal
	// completion. They are discarded here and decoded again only from the next
	// fully verified private family witness, under all original admission fences.
	return dispatchWorkflowTerminal(after.Status) || after.Status == RunStatusWaiting || after.Status == RunStatusInterrupted
}

// Candidate descendants are never accepted here. Their original captured edge
// and binding merely permit discarding this now-obsolete observation; the next
// full installed/current proof must verify every new member and owned witness.
func publicWorkflowNewReusableRows(v *helperIdentityFamilyRead, added map[string]nativePlanFamilyCheckpoint) bool {
	rootRow, ok := v.rows[v.origin]
	if !ok {
		return false
	}
	root, rootSnap, err := decodeNativePlanCheckpoint(rootRow.record, rootRow.snapshot, rootRow.generation, rootRow.owner, true)
	if err != nil || root.ID != v.origin || rootSnap.NativePlan == nil {
		return false
	}
	for id, row := range added {
		run, snap, err := decodeNativePlanCheckpoint(row.record, row.snapshot, row.generation, row.owner, true)
		if err != nil || run.ID != id || run.OriginID != v.origin || row.origin != v.origin || run.NativePlanSHA != root.NativePlanSHA || snap.NativePlan == nil || snap.NativePlan.Occurrence == nil || snap.NativePlan.SHA256 != rootSnap.NativePlan.SHA256 || actionHash(snap.NativePlan.Source) != actionHash(rootSnap.NativePlan.Source) || actionHash(snap.NativePlan.Record) != actionHash(rootSnap.NativePlan.Record) || snap.RequestID != "" || snap.ReusableInvocation == nil || !JSONValuesEqual(snap.CallerDeadline, rootSnap.CallerDeadline) {
			return false
		}
		edge := snap.ReusableInvocation
		if id != reusableChildID(edge.ParentRunID, edge.JobID, edge.Iteration) || edge.Iteration <= 0 {
			return false
		}
		parentRow, ok := v.rows[edge.ParentRunID]
		if !ok {
			parentRow, ok = added[edge.ParentRunID]
		}
		if !ok {
			return false
		}
		parent, parentSnap, err := decodeNativePlanCheckpoint(parentRow.record, parentRow.snapshot, parentRow.generation, parentRow.owner, true)
		if err != nil || parent.OriginID != v.origin || parentSnap.Definitions[parent.WorkflowRef] == nil {
			return false
		}
		job, ok := parentSnap.Definitions[parent.WorkflowRef].Jobs[edge.JobID]
		if !ok || job.Uses != run.WorkflowRef || !JSONValuesEqual(snap.Package, parentSnap.Package) {
			return false
		}
	}
	return true
}
