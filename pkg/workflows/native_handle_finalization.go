package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

type HelperNativeHandlesEvidence struct {
	Version            int                  `json:"version"`
	Kind               string               `json:"kind"`
	ExecutionAuthority string               `json:"execution_authority"`
	CurrentRun         *HelperCurrentRun    `json:"current_run"`
	ScopeDigest        string               `json:"scope_digest"`
	CaptureIdentity    string               `json:"capture_identity"`
	Finalized          bool                 `json:"finalized"`
	Handles            []HelperNativeHandle `json:"handles"`
}

type HelperNativeHandle struct {
	RunID                 string                      `json:"run_id"`
	Workflow              string                      `json:"workflow"`
	Job                   string                      `json:"job"`
	Step                  string                      `json:"step"`
	Iteration             int                         `json:"iteration"`
	AttemptID             string                      `json:"attempt_id"`
	AttemptStatus         string                      `json:"attempt_status"`
	MessageOwnerAttemptID string                      `json:"message_owner_attempt_id"`
	Attempt               int                         `json:"attempt"`
	Agent                 string                      `json:"agent"`
	WorkerPresent         bool                        `json:"worker_present"`
	Closed                bool                        `json:"closed"`
	Messages              []HelperNativeHandleMessage `json:"messages"`
}

type HelperNativeHandleMessage struct {
	MessageID          string `json:"message_id"`
	Sequence           int    `json:"sequence"`
	Generation         int64  `json:"generation"`
	Status             string `json:"status"`
	SessionFingerprint string `json:"session_fingerprint"`
	ResultSHA256       string `json:"result_sha256"`
	Terminal           bool   `json:"terminal"`
	CleanupConfirmed   bool   `json:"cleanup_confirmed"`
}

type nativeHandleAudit struct {
	scope      *nativeHandleScope
	members    map[string]*nativeHandleMember
	attempts   map[string][]byte
	workers    map[string]Worker
	workerRaw  map[string][]byte
	messages   map[string][]byte
	mailboxes  map[string][]WorkerMessage
	readBytes  int
	evidence   *HelperNativeHandlesEvidence
	logicalIDs map[string]bool
	settled    bool
}

func decodeHelperNativeHandles(raw []byte) error {
	var value struct {
		Operation string `json:"operation"`
	}
	var fields map[string]json.RawMessage
	if nativePlanStrictJSON(raw, &value) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["operation"] == nil || value.Operation != "get_current_native_handles_v1" && value.Operation != "finalize_current_native_handles_v1" {
		return fmt.Errorf("native handles accept only operation")
	}
	return nil
}

func (s *taskStateService) nativeHandles(ctx context.Context, invocation *helperInvocation, finalize bool) (*HelperNativeHandlesEvidence, error) {
	if s.executor == nil || s.executor.Workers == nil {
		return nil, fmt.Errorf("native handle manager unavailable")
	}
	if finalize && (invocation == nil || invocation.phase != "execute" && invocation.phase != "reconcile") {
		return nil, fmt.Errorf("native handle finalization requires execute or reconcile")
	}
	if finalize {
		if _, ok := ctx.Deadline(); !ok {
			return nil, fmt.Errorf("native handle finalization requires original caller deadline")
		}
	}
	current, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	original, err := s.helperNativeOriginalAttempt(ctx, current.OriginalAction.RunID, current.OriginalAction.AttemptID)
	if err != nil {
		return nil, err
	}
	coordinate := current.OriginalAction
	if original.JobID != coordinate.JobID || original.StepID != coordinate.StepID || original.Iteration != coordinate.Iteration || original.Number != coordinate.Attempt || coordinate.Generation < 1 || coordinate.Generation > current.RuntimeOwner.Generation {
		return nil, fmt.Errorf("native handle original action journal differs")
	}
	view := &verifiedNativePlanRead{id: current.OriginalAction.RunID}
	_, _, bound, err := s.executor.loadVerifiedNativePlanRead(ctx, view.id, view)
	if err != nil {
		return nil, err
	}
	if bound == nil || bound.ExpectedIdentity != current.NativePlanIdentity || view.run == nil || view.run.OriginID != current.RootRunID {
		return nil, fmt.Errorf("native handle original binding differs")
	}
	audit, err := s.store.auditNativeHandles(ctx, current, bound.Capture)
	if err != nil {
		return nil, err
	}
	if finalize {
		if err = s.executor.Workers.closeNativeHandleScope(ctx, audit); err != nil {
			return nil, err
		}
		// A durable fence or a closed status is never a cleanup receipt. Re-read
		// every historical message and actual runtime cleanup after joining.
		audit, err = s.store.auditNativeHandles(ctx, current, bound.Capture)
		if err != nil {
			return nil, err
		}
		if !audit.settled {
			return nil, fmt.Errorf("native assessment messages or cleanup remain uncertain")
		}
	}
	after, err := s.store.currentHelperRun(ctx, invocation)
	if err != nil {
		return nil, err
	}
	if *after != *current {
		return nil, fmt.Errorf("native handle owner changed")
	}
	manager := s.executor.Workers
	manager.mu.Lock()
	defer manager.mu.Unlock()
	for id := range audit.workers {
		if manager.active[id] != nil {
			return nil, fmt.Errorf("native assessment writer is active")
		}
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = audit.checkUnchanged(ctx, tx); err != nil {
		return nil, err
	}
	if finalize {
		if err = checkEffectAdmission(ctx, tx, current.RootRunID); err != nil {
			return nil, err
		}
		if err = audit.requireFences(ctx, tx); err != nil {
			return nil, err
		}
		for id, worker := range audit.workers {
			worker.Status = "closed"
			raw, _ := json.Marshal(worker)
			if _, err = tx.ExecContext(ctx, "UPDATE workers SET status='closed',record=? WHERE id=?", raw, id); err != nil {
				return nil, err
			}
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		audit.evidence.Finalized = true
		for i := range audit.evidence.Handles {
			audit.evidence.Handles[i].Closed = true
		}
	} else if audit.settled {
		var exists int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM native_handle_scopes WHERE id=?", audit.evidence.ScopeDigest).Scan(&exists); err != nil {
			return nil, err
		}
		if exists != 0 {
			if err = audit.requireFences(ctx, tx); err != nil {
				return nil, err
			}
			closed := true
			for _, handle := range audit.evidence.Handles {
				closed = closed && handle.Closed
			}
			audit.evidence.Finalized = closed
		}
	}
	return audit.evidence, nil
}

func (s *SQLiteStore) auditNativeHandles(ctx context.Context, current *HelperCurrentRun, capture *NativePlanCapture) (*nativeHandleAudit, error) {
	members, err := s.nativeHandleMembers(ctx, current.RootRunID)
	if err != nil {
		return nil, err
	}
	return s.auditNativeHandleMembers(ctx, current, capture, members)
}

// Only the prior-finalizer reader supplies an already verified request-local
// view. Independently reread membership must match its exact owned bytes BEFORE
// any decoded state supplies a native scope. Standalone get/close do not use it.
func (s *SQLiteStore) auditNativeHandlesObserved(ctx context.Context, current *HelperCurrentRun, capture *NativePlanCapture, family *helperIdentityFamilyRead) (*nativeHandleAudit, error) {
	members, err := s.nativeHandleMembers(ctx, current.RootRunID)
	if err != nil {
		return nil, err
	}
	if family == nil || family.origin != current.RootRunID || len(members) != len(family.rows) {
		return nil, fmt.Errorf("native assessment verified family differs")
	}
	for id, member := range members {
		row, ok := family.rows[id]
		if !ok || !bytes.Equal(row.record, member.record) || !bytes.Equal(row.snapshot, member.rawSnapshot) || row.generation != member.generation || row.owner != member.owner || row.origin != member.origin {
			return nil, fmt.Errorf("native assessment verified checkpoint changed")
		}
	}
	return s.auditNativeHandleMembers(ctx, current, capture, members)
}

func (s *SQLiteStore) auditNativeHandleMembers(ctx context.Context, current *HelperCurrentRun, capture *NativePlanCapture, members map[string]*nativeHandleMember) (*nativeHandleAudit, error) {
	scope, err := s.nativeHandleScope(ctx, current, capture, members)
	if err != nil {
		return nil, err
	}
	a := &nativeHandleAudit{scope: scope, members: members, attempts: map[string][]byte{}, workers: map[string]Worker{}, workerRaw: map[string][]byte{}, messages: map[string][]byte{}, mailboxes: map[string][]WorkerMessage{}, settled: true}
	for _, member := range members {
		a.readBytes += len(member.record) + len(member.rawSnapshot)
	}
	a.readBytes += scope.journalBytes
	a.evidence = &HelperNativeHandlesEvidence{Version: 1, Kind: "helper-native-handles-v1", ExecutionAuthority: "none", CurrentRun: current, ScopeDigest: nativeHandleScopeDigest(scope), CaptureIdentity: capture.Identity(), Handles: []HelperNativeHandle{}}
	selected := map[nativeHandleNode]bool{}
	for _, node := range scope.Nodes {
		selected[node] = true
	}
	all := []Attempt{}
	selectedIDs := map[string]bool{}
	selectedWorkers := map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT a.id,a.record FROM attempts a JOIN runs r ON r.id=a.run_id WHERE r.id=? OR r.origin_id=? ORDER BY a.run_id,a.job_id,a.step_id,a.iteration,a.number LIMIT 8193`, current.RootRunID, current.RootRunID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var raw []byte
		var attempt Attempt
		if err = rows.Scan(&id, &raw); err == nil {
			err = decodeJSONWithNumbers(raw, &attempt)
		}
		if err != nil {
			rows.Close()
			return nil, err
		}
		if id != attempt.ID || len(all) == maxNativeHandleRows {
			rows.Close()
			return nil, fmt.Errorf("native assessment attempt enumeration exceeds bounds or differs")
		}
		a.readBytes += len(raw)
		if a.readBytes > maxNativeHandleReadBytes {
			rows.Close()
			return nil, fmt.Errorf("native assessment journals exceed byte bound")
		}
		a.attempts[id] = raw
		all = append(all, attempt)
		if selected[nativeHandleNode{attempt.RunID, attempt.JobID}] {
			selectedIDs[id] = true
			if attempt.TaskAttemptID != "" {
				selectedIDs[attempt.TaskAttemptID] = true
			}
			if attempt.AgentTask != nil {
				selectedWorkers[attempt.AgentTask.Reference] = true
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, attempt := range all {
		inside := selected[nativeHandleNode{attempt.RunID, attempt.JobID}]
		if attempt.AgentTask == nil {
			if inside && attempt.Status == RunStatusSucceeded {
				m := members[attempt.RunID]
				w := m.snapshot.Definitions[m.run.WorkflowRef]
				if w == nil {
					return nil, fmt.Errorf("native assessment definition missing")
				}
				for i, step := range w.Jobs[attempt.JobID].Steps {
					if stepID(step, i) == attempt.StepID && step.Uses == "agent/run" {
						return nil, fmt.Errorf("native assessment successful dispatch journal is missing")
					}
				}
			}
			continue
		}
		if !inside {
			if selectedWorkers[attempt.AgentTask.Reference] {
				return nil, fmt.Errorf("native assessment worker is shared outside its subtree")
			}
			continue
		}
		m := members[attempt.RunID]
		w := m.snapshot.Definitions[m.run.WorkflowRef]
		job, ok := w.Jobs[attempt.JobID]
		if !ok || !nativeHandleTerminal(attempt.Status) && attempt.Status != RunStatusRunning && attempt.Status != RunStatusInterrupted && attempt.Status != RunStatusNeedsAttention {
			return nil, fmt.Errorf("native assessment attempt is incomplete")
		}
		direct := false
		for i, step := range job.Steps {
			if stepID(step, i) == attempt.StepID && step.Uses == "agent/run" && !hasLifecycle(step) && !isStepBlock(step) {
				direct = true
			}
		}
		if !direct {
			return nil, fmt.Errorf("native assessment dispatch is not an original direct native step")
		}
		workerID := attempt.AgentTask.Reference
		messageOwner := attempt.ID
		if attempt.TaskAttemptID != "" && attempt.TaskAttemptID != attempt.ID {
			messageOwner = attempt.TaskAttemptID
			var original *Attempt
			for i := range all {
				if all[i].ID == messageOwner {
					original = &all[i]
					break
				}
			}
			if original == nil || !selected[nativeHandleNode{original.RunID, original.JobID}] || original.AgentTask == nil || original.TaskAttemptID != "" && original.TaskAttemptID != original.ID || original.AgentTask.Reference != workerID || original.JobID != attempt.JobID || original.StepID != attempt.StepID || original.Iteration != attempt.Iteration || original.InputFingerprint != attempt.InputFingerprint || members[original.RunID].run.WorkflowRef != m.run.WorkflowRef || actionHash(original.AgentTask.Input.Definition) != actionHash(attempt.AgentTask.Input.Definition) || actionHash(original.AgentTask.Input.Skill) != actionHash(attempt.AgentTask.Input.Skill) || original.AgentTask.Input.Workspace != attempt.AgentTask.Input.Workspace {
				return nil, fmt.Errorf("native assessment recovered task alias differs")
			}
			if original.RunID == attempt.RunID {
				if original.Number >= attempt.Number {
					return nil, fmt.Errorf("native assessment recovered attempt order differs")
				}
			} else {
				logical := nativeString(m.snapshot.Metadata, "iteration_logical_run_id")
				if logical == "" || logical != nativeString(members[original.RunID].snapshot.Metadata, "iteration_logical_run_id") {
					return nil, fmt.Errorf("native assessment recovered logical occurrence differs")
				}
			}
		}
		worker, known := a.workers[workerID]
		if !known {
			var raw []byte
			err = s.db.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=?", workerID).Scan(&raw)
			if err == nil {
				a.readBytes += len(raw)
				if a.readBytes > maxNativeHandleReadBytes {
					return nil, fmt.Errorf("native assessment journals exceed byte bound")
				}
				err = decodeJSONWithNumbers(raw, &worker)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if err == nil {
				a.workers[workerID] = worker
				a.workerRaw[workerID] = raw
				known = true
			}
		}
		handle := HelperNativeHandle{RunID: attempt.RunID, Workflow: m.run.WorkflowRef, Job: attempt.JobID, Step: attempt.StepID, Iteration: attempt.Iteration, AttemptID: attempt.ID, AttemptStatus: attempt.Status, MessageOwnerAttemptID: messageOwner, Attempt: attempt.Number, Agent: workerID, WorkerPresent: known, Closed: !known, Messages: []HelperNativeHandleMessage{}}
		if known {
			if worker.Skill != nil {
				return nil, fmt.Errorf("native assessment supplied-skill child handles require independent enumeration")
			}
			if worker.ID != workerID || worker.RunID != current.RootRunID || worker.ParentID != "" || worker.Definition == nil || actionHash(worker.Definition) != actionHash(attempt.AgentTask.Input.Definition) || actionHash(worker.Skill) != actionHash(attempt.AgentTask.Input.Skill) || worker.TaskWorkspace != attempt.AgentTask.Input.Workspace {
				return nil, fmt.Errorf("native assessment worker binding differs")
			}
			handle.Closed = worker.Status == "closed"
			messages, read := a.mailboxes[worker.ID]
			if !read {
				messages, err = s.nativeHandleMessages(ctx, worker, selectedIDs, a)
				if err != nil {
					return nil, err
				}
				a.mailboxes[worker.ID] = messages
			}
			for _, message := range messages {
				if messageOwner != attempt.ID || message.TaskAttemptID != attempt.ID {
					continue
				}
				clean, err := s.nativeHandleMessageClean(ctx, worker, message)
				if err != nil {
					return nil, err
				}
				terminal := nativeHandleTerminal(message.Status) && !message.FinishedAt.IsZero()
				if !terminal || !clean {
					a.settled = false
				}
				handle.Messages = append(handle.Messages, HelperNativeHandleMessage{message.ID, message.Sequence, message.Generation, message.Status, NativeTaskSessionFingerprint(message.Result.SessionID), actionHash(message.Result), terminal, clean})
			}
			if len(handle.Messages) == 0 && attempt.Status == RunStatusSucceeded && messageOwner == attempt.ID {
				return nil, fmt.Errorf("native assessment successful attempt has no actual message")
			}
		} else if attempt.Status == RunStatusSucceeded {
			return nil, fmt.Errorf("native assessment successful worker is missing")
		}
		a.evidence.Handles = append(a.evidence.Handles, handle)
	}
	if len(a.evidence.Handles) == 0 {
		return nil, fmt.Errorf("native assessment subtree contains no dispatched handles")
	}
	emitted := map[string]bool{}
	for _, handle := range a.evidence.Handles {
		for _, message := range handle.Messages {
			if emitted[message.MessageID] {
				return nil, fmt.Errorf("native assessment message has ambiguous ownership")
			}
			emitted[message.MessageID] = true
		}
	}
	if len(emitted) != len(a.messages) {
		return nil, fmt.Errorf("native assessment message has no original owner")
	}
	// A terminal helper/native job can retain an unresolved original runtime
	// record. Audit the complete selected attempt set as well as mailbox turns;
	// the current finalizer's own invocation is outside its direct Needs scope.
	logicalIDs := map[string]bool{}
	for id := range selectedIDs {
		logicalIDs[id] = true
	}
	for id := range a.messages {
		logicalIDs[id] = true
	}
	a.logicalIDs = logicalIDs
	for id := range logicalIDs {
		var pending int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM invocations WHERE run_id=? AND state!='cleaned' AND json_extract(CAST(record AS TEXT),'$.logical_invocation_id')=?`, current.RootRunID, id).Scan(&pending); err != nil {
			return nil, err
		}
		if pending != 0 {
			a.settled = false
		}
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM tool_calls WHERE run_id=? AND invocation_id=? AND status IN ('dispatched','uncertain')", current.RootRunID, id).Scan(&pending); err != nil {
			return nil, err
		}
		if pending != 0 {
			a.settled = false
		}
	}
	// A lost physical completion remains historical. Only a later completed
	// alias and terminal, cleaned messages from an older execution establish
	// that its original task has no surviving writer. Never rewrite that row.
	for _, handle := range a.evidence.Handles {
		var physical Attempt
		for _, attempt := range all {
			if attempt.ID == handle.AttemptID {
				physical = attempt
				break
			}
		}
		if nativeHandleTerminal(physical.Status) && !physical.FinishedAt.IsZero() {
			continue
		}
		recovered := false
		if schemaPhase(physical.Phase) && physical.TaskAttemptID == physical.ID && len(handle.Messages) > 0 {
			for _, alias := range a.evidence.Handles {
				if alias.AttemptID != handle.AttemptID && alias.MessageOwnerAttemptID == handle.AttemptID && alias.AttemptStatus == RunStatusSucceeded {
					for _, attempt := range all {
						if attempt.ID == alias.AttemptID && !attempt.FinishedAt.IsZero() {
							recovered = true
						}
					}
				}
			}
			for _, message := range handle.Messages {
				recovered = recovered && message.Terminal && message.CleanupConfirmed && message.Generation > 0 && message.Generation < current.RuntimeOwner.Generation
			}
		}
		if !recovered {
			a.settled = false
		}
	}
	raw, _ := json.Marshal(a.evidence)
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("native assessment evidence exceeds protocol limit")
	}
	return a, nil
}

func (s *SQLiteStore) nativeHandleMessages(ctx context.Context, worker Worker, selectedIDs map[string]bool, a *nativeHandleAudit) ([]WorkerMessage, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,record FROM messages WHERE worker_id=? ORDER BY sequence LIMIT 8193", worker.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkerMessage{}
	for rows.Next() {
		var id string
		var raw []byte
		var message WorkerMessage
		if err = rows.Scan(&id, &raw); err == nil {
			err = decodeJSONWithNumbers(raw, &message)
		}
		if err != nil {
			return nil, err
		}
		if len(a.messages) == maxNativeHandleRows || id != message.ID || message.WorkerID != worker.ID || !selectedIDs[message.TaskAttemptID] || message.Sequence != len(out)+1 {
			return nil, fmt.Errorf("native assessment mailbox is incomplete or shared outside its subtree")
		}
		a.messages[id] = raw
		a.readBytes += len(raw)
		if a.readBytes > maxNativeHandleReadBytes {
			return nil, fmt.Errorf("native assessment journals exceed byte bound")
		}
		out = append(out, message)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) nativeHandleMessageClean(ctx context.Context, worker Worker, message WorkerMessage) (bool, error) {
	return nativeHandleMessageClean(ctx, s.db, worker, message)
}

func nativeHandleMessageClean(ctx context.Context, q managedWorkerHoldQuery, worker Worker, message WorkerMessage) (bool, error) {
	if err := managedWorkerHold(ctx, q, worker.ID); err != nil {
		if errors.Is(err, ErrActionIntegrity) {
			return false, nil
		}
		return false, err
	}
	if worker.SkillTurnUncertain || message.UnsafeFailureClass != "" || message.FailureClass == RunStatusNeedsAttention {
		return false, nil
	}
	var pending int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM tool_calls WHERE run_id=? AND invocation_id=? AND status IN ('dispatched','uncertain')", worker.RunID, message.ID).Scan(&pending); err != nil {
		return false, err
	}
	if pending != 0 {
		return false, nil
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM invocations WHERE run_id=? AND state!='cleaned' AND (COALESCE(json_extract(CAST(record AS TEXT),'$.logical_invocation_id'),'')='' OR json_extract(CAST(record AS TEXT),'$.logical_invocation_id')=?)`, worker.RunID, message.ID).Scan(&pending); err != nil {
		return false, err
	}
	return pending == 0, nil
}

func (a *nativeHandleAudit) checkUnchanged(ctx context.Context, tx *sql.Tx) error {
	if err := checkFence(ctx, tx); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM runs WHERE id=? OR origin_id=?", a.scope.RootID, a.scope.RootID).Scan(&count); err != nil {
		return err
	}
	if count != len(a.members) {
		return fmt.Errorf("native assessment family changed")
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM attempts WHERE run_id IN (SELECT id FROM runs WHERE id=? OR origin_id=?)", a.scope.RootID, a.scope.RootID).Scan(&count); err != nil {
		return err
	}
	if count != len(a.attempts) {
		return fmt.Errorf("native assessment attempts changed")
	}
	for id, m := range a.members {
		var raw, snap []byte
		var gen int64
		var owner, origin string
		if err := tx.QueryRowContext(ctx, "SELECT record,snapshot,generation,owner,origin_id FROM runs WHERE id=?", id).Scan(&raw, &snap, &gen, &owner, &origin); err != nil {
			return err
		}
		if !bytes.Equal(raw, m.record) || !bytes.Equal(snap, m.rawSnapshot) || gen != m.generation || owner != m.owner || origin != m.origin {
			return fmt.Errorf("native assessment checkpoint changed")
		}
	}
	for _, item := range []struct {
		table string
		rows  map[string][]byte
	}{{"attempts", a.attempts}, {"workers", a.workerRaw}, {"messages", a.messages}} {
		for id, before := range item.rows {
			var raw []byte
			if err := tx.QueryRowContext(ctx, "SELECT record FROM "+item.table+" WHERE id=?", id).Scan(&raw); err != nil {
				return err
			}
			if !bytes.Equal(raw, before) {
				return fmt.Errorf("native assessment journal changed")
			}
		}
	}
	observed := 0
	for id := range a.workers {
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE worker_id=?", id).Scan(&count); err != nil {
			return err
		}
		observed += count
	}
	if observed != len(a.messages) {
		return fmt.Errorf("native assessment mailbox enumeration changed")
	}
	// Generic provider-created workers have no native attempt coordinate in
	// this closed protocol. Refuse the entire receipt rather than omit writers.
	for id := range a.workers {
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM workers WHERE parent_id=?", id).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("native assessment has unenumerated child workers")
		}
	}
	return nil
}

func (a *nativeHandleAudit) requireFences(ctx context.Context, tx *sql.Tx) error {
	key := a.evidence.ScopeDigest
	raw, _ := json.Marshal(a.scope)
	var stored []byte
	if err := tx.QueryRowContext(ctx, "SELECT record FROM native_handle_scopes WHERE id=? AND root_id=?", key, a.scope.RootID).Scan(&stored); err != nil {
		return err
	}
	if !bytes.Equal(raw, stored) {
		return fmt.Errorf("native assessment retained scope changed")
	}
	for _, node := range a.scope.Nodes {
		var actual string
		if err := tx.QueryRowContext(ctx, "SELECT scope_id FROM native_handle_jobs WHERE run_id=? AND job_id=?", node.RunID, node.JobID).Scan(&actual); err != nil {
			return err
		}
		if actual != key {
			return fmt.Errorf("native assessment job fence differs")
		}
	}
	for id := range a.workers {
		var actual string
		if err := tx.QueryRowContext(ctx, "SELECT scope_id FROM native_handle_workers WHERE worker_id=?", id).Scan(&actual); err != nil {
			return err
		}
		if actual != key {
			return fmt.Errorf("native assessment worker fence differs")
		}
	}
	return nil
}

func (m *WorkerManager) closeNativeHandleScope(ctx context.Context, a *nativeHandleAudit) error {
	m.mu.Lock()
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	defer tx.Rollback()
	if err = a.checkUnchanged(ctx, tx); err == nil {
		err = checkEffectAdmission(ctx, tx, a.scope.RootID)
	}
	key := a.evidence.ScopeDigest
	raw, _ := json.Marshal(a.scope)
	if err == nil {
		_, err = tx.ExecContext(ctx, "INSERT INTO native_handle_scopes VALUES(?,?,?) ON CONFLICT DO NOTHING", key, a.scope.RootID, raw)
	}
	if err == nil {
		for _, node := range a.scope.Nodes {
			if _, err = tx.ExecContext(ctx, "INSERT INTO native_handle_jobs VALUES(?,?,?) ON CONFLICT DO NOTHING", node.RunID, node.JobID, key); err != nil {
				break
			}
		}
	}
	if err == nil {
		for id := range a.workers {
			if _, err = tx.ExecContext(ctx, "INSERT INTO native_handle_workers VALUES(?,?) ON CONFLICT DO NOTHING", id, key); err != nil {
				break
			}
		}
	}
	if err == nil {
		err = a.requireFences(ctx, tx)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		m.mu.Unlock()
		return err
	}
	ids := make([]string, 0, len(a.workers))
	for id := range a.workers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	done := []chan struct{}{}
	for _, id := range ids {
		if cancel := m.active[id]; cancel != nil {
			if m.activeRuns[id] != a.scope.RootID {
				m.mu.Unlock()
				return fmt.Errorf("native assessment writer belongs to another root")
			}
			cancel()
			done = append(done, m.done[id])
		}
	}
	m.mu.Unlock()
	for _, stopped := range done {
		if stopped == nil {
			return fmt.Errorf("native assessment writer has no join handle")
		}
		select {
		case <-stopped:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// This is a read-only final fence, not close authority. Closed labels and
// previously observed cleanup never substitute for fresh lifecycle checks.
func (a *nativeHandleAudit) checkPriorFinalizerClosed(ctx context.Context, tx *sql.Tx) error {
	if !a.settled {
		return fmt.Errorf("prior finalizer messages or cleanup remain uncertain")
	}
	if err := a.requireFences(ctx, tx); err != nil {
		return err
	}
	for _, handle := range a.evidence.Handles {
		if !handle.Closed {
			return fmt.Errorf("prior finalizer worker remains open")
		}
	}
	for id, worker := range a.workers {
		for _, message := range a.mailboxes[id] {
			clean, err := nativeHandleMessageClean(ctx, tx, worker, message)
			if err != nil {
				return err
			}
			if !clean {
				return fmt.Errorf("prior finalizer runtime cleanup changed")
			}
		}
	}
	for id := range a.logicalIDs {
		var pending int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM invocations WHERE run_id=? AND state!='cleaned' AND json_extract(CAST(record AS TEXT),'$.logical_invocation_id')=?`, a.scope.RootID, id).Scan(&pending); err != nil {
			return err
		}
		if pending != 0 {
			return fmt.Errorf("prior finalizer runtime remains active")
		}
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM tool_calls WHERE run_id=? AND invocation_id=? AND status IN ('dispatched','uncertain')", a.scope.RootID, id).Scan(&pending); err != nil {
			return err
		}
		if pending != 0 {
			return fmt.Errorf("prior finalizer tool remains uncertain")
		}
	}
	a.evidence.Finalized = true
	return ctx.Err()
}
