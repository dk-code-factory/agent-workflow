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
	claimed := false
	added := map[string]nativePlanFamilyCheckpoint{}
	total := v.bytes
	seen := map[string]bool{}
	for rows.Next() {
		var id, owner, origin string
		var record, snapshot []byte
		var generation int64
		if err = rows.Scan(&id, &record, &snapshot, &generation, &owner, &origin); err != nil {
			return err
		}
		prior, ok := v.rows[id]
		seen[id] = true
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
	if err = rows.Close(); err != nil {
		return err
	}
	if err = v.required.checkFinal(ctx, tx, seen); err != nil {
		return err
	}
	if len(added) > 0 {
		if len(v.rows)+len(added) > MaxHelperFiles {
			return nativePlanInvalid()
		}
		valid, err := publicWorkflowNewChildRows(ctx, tx, v, added)
		if err != nil {
			return err
		}
		if !valid {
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

// Claim, normal completion and suspended recovery outcomes retain the same
// immutable admitted snapshot and SQL generation. Their owner change invalidates
// this observation, never helper
// authority. Replacement owners, new generations and source changes stay errors.
func publicWorkflowOriginalOwnerTransition(id string, prior nativePlanFamilyCheckpoint, record, snapshot []byte, generation int64, owner, origin string) bool {
	if prior.generation != generation || generation <= 0 || prior.origin != origin || id != origin || !bytes.Equal(prior.snapshot, snapshot) {
		return false
	}
	before, _, err := decodeNativePlanCheckpoint(prior.record, prior.snapshot, prior.generation, prior.owner, true)
	if err != nil || before.ID != id {
		return false
	}
	claimed := prior.owner == "" && owner != "" && before.Status == RunStatusQueued
	if !claimed && (prior.owner == "" || owner != "" || before.Status != RunStatusRunning) {
		return false
	}
	after, _, err := decodeNativePlanCheckpoint(record, snapshot, generation, owner, true)
	if err != nil || after.ID != before.ID || after.OriginID != before.OriginID || after.WorkflowRef != before.WorkflowRef || after.NativePlanSHA != before.NativePlanSHA || after.Version != before.Version || !after.StartedAt.Equal(before.StartedAt) {
		return false
	}
	if claimed {
		// Claim and the first fenced job checkpoint may both finish during
		// this proof. Discard their combined advancement, then verify the
		// complete current family again before exposing any runtime fields.
		return after.Status == RunStatusRunning
	}
	// Jobs, attempts, outputs and outcome fields legitimately advance at normal
	// completion. They are discarded here and decoded again only from the next
	// fully verified private family witness, under all original admission fences.
	return dispatchWorkflowTerminal(after.Status) || after.Status == RunStatusWaiting || after.Status == RunStatusInterrupted || after.Status == RunStatusNeedsAttention
}

// Candidate descendants are never accepted here. Their original captured edge
// and binding merely permit discarding this now-obsolete observation; the next
// full installed/current proof must verify every new member and owned witness.
func publicWorkflowNewChildRows(ctx context.Context, tx *sql.Tx, v *helperIdentityFamilyRead, added map[string]nativePlanFamilyCheckpoint) (bool, error) {
	rootRow, ok := v.rows[v.origin]
	if !ok {
		return false, nil
	}
	root, rootSnap, err := decodeNativePlanCheckpoint(rootRow.record, rootRow.snapshot, rootRow.generation, rootRow.owner, true)
	if err != nil || root.ID != v.origin || rootSnap.NativePlan == nil {
		return false, nil
	}
	type member struct {
		run  *Run
		snap Snapshot
	}
	members := map[string]member{}
	for id, row := range v.rows {
		run, snap, err := decodeNativePlanCheckpoint(row.record, row.snapshot, row.generation, row.owner, true)
		if err != nil {
			return false, nil
		}
		members[id] = member{run, snap}
		if err = ctx.Err(); err != nil {
			return false, err
		}
	}
	ordered := map[string]bool{}
	for id, row := range added {
		run, snap, err := decodeNativePlanCheckpoint(row.record, row.snapshot, row.generation, row.owner, true)
		if err != nil || run.ID != id || run.OriginID != v.origin || row.origin != v.origin || run.NativePlanSHA != root.NativePlanSHA || snap.NativePlan == nil || snap.NativePlan.Occurrence == nil || snap.NativePlan.SHA256 != rootSnap.NativePlan.SHA256 || actionHash(snap.NativePlan.Source) != actionHash(rootSnap.NativePlan.Source) || actionHash(snap.NativePlan.Record) != actionHash(rootSnap.NativePlan.Record) || snap.RequestID != "" || !JSONValuesEqual(snap.CallerDeadline, rootSnap.CallerDeadline) {
			return false, nil
		}
		members[id] = member{run, snap}
		if snap.ReusableInvocation == nil && nativeString(snap.Metadata, "native_plan_validation_of") == "" {
			ordered[id] = true
		}
		if err = ctx.Err(); err != nil {
			return false, err
		}
	}
	// Use the same independent admitted-item/immutable-plan comparison as the
	// full family verifier, through THIS final transaction. No nested store read
	// may wait for another connection while this one is held.
	admissions := map[string]nativePlanOrderedAdmission{}
	if len(ordered) > 0 {
		for parentID, parent := range members {
			definition := parent.snap.Definitions[parent.run.WorkflowRef]
			if definition == nil {
				return false, nil
			}
			for jobID, job := range definition.Jobs {
				if job.ForEach != nil {
					if err := readNativePlanOrderedAdmissions(ctx, tx, parentID, jobID, ordered, admissions); err != nil {
						return false, err
					}
				}
			}
		}
	}
	for id := range added {
		child := members[id]
		if validation := nativeString(child.snap.Metadata, "native_plan_validation_of"); validation != "" {
			// This is the one recovery-validation shape created by
			// validateCompletedContainerActions, not an authored child edge.
			if validation != v.origin || child.snap.ReusableInvocation != nil || child.run.WorkflowRef != root.WorkflowRef || !JSONValuesEqual(child.snap.Inputs, rootSnap.Inputs) || !JSONValuesEqual(child.snap.Package, rootSnap.Package) {
				return false, nil
			}
			continue
		}
		var parentID, jobID string
		if edge := child.snap.ReusableInvocation; edge != nil {
			if id != reusableChildID(edge.ParentRunID, edge.JobID, edge.Iteration) || edge.Iteration <= 0 {
				return false, nil
			}
			parentID, jobID = edge.ParentRunID, edge.JobID
		} else {
			admission, ok := admissions[id]
			if !ok {
				return false, nil
			}
			if !(len(admission.inputs) == 0 && len(child.snap.Inputs) == 0 || JSONValuesEqual(admission.inputs, child.snap.Inputs)) {
				return false, nil
			}
			parentID, jobID = admission.parent, admission.job
		}
		parent, ok := members[parentID]
		if !ok || parent.run.OriginID != v.origin || parent.snap.Definitions[parent.run.WorkflowRef] == nil {
			return false, nil
		}
		job, ok := parent.snap.Definitions[parent.run.WorkflowRef].Jobs[jobID]
		ref, refErr := CanonicalLocalRef(job.Uses)
		if !ok || refErr != nil || ref != child.run.WorkflowRef || !JSONValuesEqual(child.snap.Package, parent.snap.Package) || (child.snap.ReusableInvocation == nil) != (job.ForEach != nil) {
			return false, nil
		}
		if err = ctx.Err(); err != nil {
			return false, err
		}
	}
	return true, nil
}
