package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// Only the captured check_prepare consumer of an original native continuation
// can prepare a closed original session. This is not a public observation or a
// blanket resume of workers: it runs after this helper's durable admission and
// before either the real physical boundary or its configured test boundary.
func (e *Executor) prepareClosedNativeContinuation(ctx context.Context, step Step, ac ActionContext, input json.RawMessage) error {
	if len(step.Argv) == 0 || step.Argv[len(step.Argv)-1] != "check_prepare" || len(step.Input) != 5 {
		return nil
	}
	for _, name := range []string{"plan", "claim", "agent", "round", "publication"} {
		if step.Input[name] != "${{ inputs."+name+" }}" {
			return nil
		}
	}
	var hint struct {
		Agent string `json:"agent"`
	}
	if err := json.Unmarshal(input, &hint); err != nil || hint.Agent == "" || e.Workers == nil {
		return nil
	}
	store := invocationStore(e.Store)
	if store == nil || e.Workers.Store != store {
		return fmt.Errorf("native continuation requires its original worker store")
	}
	// This preliminary status read grants nothing. A closed hint must pass the
	// complete captured-source/history proof and the same-transaction fence below.
	var status string
	if err := store.db.QueryRowContext(ctx, "SELECT status FROM workers WHERE id=?", hint.Agent).Scan(&status); err != nil {
		return err
	}
	if status != "closed" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if originalCallerDeadline(ctx) == nil {
		// Legacy callers keep the unchanged closed-reader refusal. No session
		// mutation is available without a retained original end.
		return nil
	}
	s := &taskStateService{store: store, executor: e}
	invocation := &helperInvocation{helperCoordinate(ac), "execute"}
	entry, err := s.nativeContinuationView(ctx, invocation)
	if err != nil {
		return err
	}
	_, rootSnapshot, err := entry.checkpoint(entry.current.RootRunID)
	if err != nil {
		return err
	}
	if rootSnapshot.CallerDeadline == nil || *rootSnapshot.CallerDeadline != *originalCallerDeadline(ctx) {
		return fmt.Errorf("closed native continuation caller differs from retained original end")
	}
	selection, err := selectNativeContinuation(ctx, entry)
	if err != nil {
		return err
	}
	frame, err := store.nativeContinuationFrame(ctx, entry, selection)
	if err != nil {
		return err
	}
	var evidence *HelperNativeContinuationEvidence
	var observed Worker
	if len(frame["worker"]) == 1 && decodeJSONWithNumbers(frame["worker"][0].Raw, &observed) == nil && observed.Skill != nil {
		selectedEntry, engineRaw, readErr := s.selectedNativeDependencyView(ctx, invocation)
		if readErr != nil {
			return readErr
		}
		if *entry.current != *selectedEntry.current || entry.capture.Identity() != selectedEntry.capture.Identity() {
			return fmt.Errorf("selected continuation owner or source changed")
		}
		entry = selectedEntry
		selection, err = selectNativeContinuationKind(ctx, entry, true)
		if err != nil {
			return err
		}
		frame, err = s.selectedNativeContinuationFrame(ctx, entry, selection)
		if err != nil {
			return err
		}
		selected, projectErr := s.projectSelectedNativeContinuation(ctx, entry, selection, frame, engineRaw, "closed")
		if projectErr != nil {
			return projectErr
		}
		evidence = selected.Continuation
	} else {
		evidence, err = s.projectNativeContinuationStatus(ctx, entry, selection, frame, "closed")
		if err != nil {
			return err
		}
	}
	var helper ActionAttempt
	if decodeJSONWithNumbers(frame["helper"][0].Raw, &helper) != nil || helper.State != "admitted" || helper.Attempt.Status != RunStatusRunning || helper.Context != ac || helper.Context.Generation != entry.current.RuntimeOwner.Generation || evidence.Latest.Generation >= entry.current.RuntimeOwner.Generation {
		return fmt.Errorf("closed native continuation requires a current pending helper and historical session")
	}
	for _, message := range evidence.Messages {
		if message.Generation >= entry.current.RuntimeOwner.Generation {
			return fmt.Errorf("closed native continuation history is not from a prior owner")
		}
	}
	// Reopening preserves this exact original end, just as Resume does. No
	// lifecycle preparation can renew an elapsed or independently shortened end.
	originalEnd := originalCallerDeadline(ctx)
	final, err := s.nativeContinuationView(ctx, invocation)
	if err != nil {
		return err
	}
	if *entry.current != *final.current || entry.capture.Identity() != final.capture.Identity() {
		return fmt.Errorf("native continuation ownership or source changed")
	}
	return e.Workers.reopenAgentTaskChecked(ctx, entry.current.RootRunID, evidence.Agent, evidence.Role, func(tx *sql.Tx) error {
		return s.checkClosedNativeContinuation(ctx, tx, entry, final, selection, frame, originalEnd)
	})
}

// This final fence is used only inside the original worker reopen transaction.
func (s *taskStateService) checkClosedNativeContinuation(ctx context.Context, tx *sql.Tx, entry, final *helperNativeContinuationView, selection *nativeContinuationSelection, frame nativeContinuationFrame, originalEnd *CallerDeadline) error {
	if selection.selected {
		if err := s.checkSelectedNativeContinuation(ctx, tx, entry, final, selection, frame); err != nil {
			return err
		}
		if current := originalCallerDeadline(ctx); current == nil || *current != *originalEnd {
			return fmt.Errorf("selected continuation caller deadline changed")
		}
		return ctx.Err()
	}
	if err := entry.family.checkRows(ctx, tx); err != nil {
		return err
	}
	if err := final.family.checkRows(ctx, tx); err != nil {
		return err
	}
	if err := checkFence(ctx, tx); err != nil {
		return err
	}
	if err := checkEffectAdmission(ctx, tx, entry.current.RuntimeOwner.RunID); err != nil {
		return err
	}
	var admitted string
	if err := tx.QueryRowContext(ctx, "SELECT run_id FROM admission_requests WHERE request_id=?", entry.current.Provenance.AdmissionRequestID()).Scan(&admitted); err != nil || admitted != entry.current.RootRunID {
		return fmt.Errorf("native continuation admission changed: %v", err)
	}
	var finalizing bool
	if err := tx.QueryRowContext(ctx, "SELECT finalizing FROM executions WHERE run_id=? AND generation=?", entry.current.RuntimeOwner.RunID, entry.current.RuntimeOwner.Generation).Scan(&finalizing); err != nil || finalizing {
		return fmt.Errorf("native continuation owner is finalizing: %v", err)
	}
	again, err := readNativeContinuationFrame(ctx, tx, entry.current.RootRunID, selection)
	if err != nil {
		return err
	}
	if actionHash(frame) != actionHash(again) {
		return fmt.Errorf("native continuation journal, worker, message or usage changed")
	}
	if current := originalCallerDeadline(ctx); current == nil || *current != *originalEnd {
		return fmt.Errorf("native continuation caller deadline changed")
	}
	return ctx.Err()
}
