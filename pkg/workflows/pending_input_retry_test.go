package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"
)

// This fixture produces a real original wait, backup and restored quarantine.
// Native providers remain deterministic; no database is fabricated as a restore.
func restoredPendingRetryFixture(t *testing.T, sources ...string) (*Executor, *SQLiteStore, *Run, ExternalInputGate, *atomic.Int32) {
	t.Helper()
	ctx := t.Context()
	calls := &atomic.Int32{}
	selected := waitSource
	if len(sources) > 0 {
		selected = sources[0]
	}
	e, s := durableExecutor(t, selected, agentFunc(func(context.Context, AgentRequest) (map[string]any, error) {
		calls.Add(1)
		return map[string]any{}, nil
	}))
	if len(sources) > 1 {
		writeWorkflow(t, e.WorkspaceDir, "child.yml", sources[1])
	}
	tick, err := helperMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	deadline, err := CaptureCallerDeadline(tick + 30_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	run, err := nativeTestExecutor(t, e).Run(ctx, RunRequest{Ref: "workflows/main.yml", callerDeadline: deadline})
	if err != nil || run.Status != RunStatusWaiting {
		t.Fatal(run, err)
	}
	gate := inputGate(t, s, run.ID)
	owner, err := ownership.Own(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	backup := filepath.Join(t.TempDir(), "original.db")
	if err = s.Backup(ctx, backup, owner); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = RestoreDatabase(ctx, s.Dir, backup, owner); err != nil {
		t.Fatal(err)
	}
	next, err := OpenSQLite(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { next.Close() })
	e.Store = next
	run, _, err = next.Load(ctx, run.ID)
	if err != nil || run.FailureClass != "restore_uncertainty" {
		t.Fatal(run, err)
	}
	return e, next, run, gate, calls
}
func readPendingRetry(t *testing.T, s *SQLiteStore, id string) *pendingInputRetry {
	t.Helper()
	var raw []byte
	if err := s.db.QueryRow("SELECT record FROM input_gates WHERE id=?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var gate ExternalInputGate
	if err := decodeInputGate(raw, &gate); err != nil {
		t.Fatal(err)
	}
	return gate.retryAck
}
func mutatePendingRetry(t *testing.T, s *SQLiteStore, id string, change func(*ExternalInputGate)) {
	t.Helper()
	var raw []byte
	if err := s.db.QueryRow("SELECT record FROM input_gates WHERE id=?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var gate ExternalInputGate
	if err := decodeInputGate(raw, &gate); err != nil {
		t.Fatal(err)
	}
	change(&gate)
	raw, err := marshalInputGate(gate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE input_gates SET state=?,record=? WHERE id=?", gate.State, raw, id); err != nil {
		t.Fatal(err)
	}
}
func TestPendingInputRetrySurvivesRestoreAckAnswerReopenAndOneContinuation(t *testing.T) {
	e, s, run, gate, calls := restoredPendingRetryFixture(t)
	ctx := t.Context()
	if _, err := s.QueueResume(ctx, run.ID, "", false, 128); err == nil {
		t.Fatal("missing explicit acknowledgement accepted")
	}
	waiting, err := s.QueueResume(ctx, run.ID, "", true, 128)
	if err != nil || waiting.Status != RunStatusWaiting {
		t.Fatal(waiting, err)
	}
	grant := readPendingRetry(t, s, gate.ID)
	if grant == nil || grant.Origin != run.ID || grant.Generation != run.Generation {
		t.Fatal(grant)
	}
	if retry, err := s.ExecutionRetry(ctx, run.ID, run.Generation); err != nil || retry {
		t.Fatal("pending grant became ambient execution retry", retry, err)
	}
	public, err := s.Inputs(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(public)
	if bytes.Contains(raw, []byte("pending_retry")) || public[0].Fingerprint != gate.Fingerprint {
		t.Fatal("private grant leaked/changed public gate")
	}
	// Legitimate gate acceptance and a reopened store retain the private grant.
	answerGate(t, s, gate)
	dir := s.Dir
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	e.Store = reopened
	if readPendingRetry(t, reopened, gate.ID) == nil {
		t.Fatal("acknowledgement lost on reopen")
	}
	if err = reopened.QueueInputContinuations(ctx, 128); err != nil {
		t.Fatal(err)
	}
	queued, _, err := reopened.Load(ctx, run.ID)
	if err != nil || queued.Generation != run.Generation+1 || queued.Status != RunStatusQueued {
		t.Fatal(queued, err)
	}
	retry, err := reopened.ExecutionRetry(ctx, run.ID, queued.Generation)
	if err != nil || !retry {
		t.Fatal("original acknowledgement lost", retry, err)
	}
	if readPendingRetry(t, reopened, gate.ID).UsedGeneration != queued.Generation {
		t.Fatal("original gate grant not consumed with queue")
	}
	if err = reopened.QueueInputContinuations(ctx, 128); err != nil {
		t.Fatal(err)
	}
	done, err := nativeTestExecutor(t, e).Resume(ctx, run.ID, nil, retry)
	if err != nil || done.Status != RunStatusSucceeded || calls.Load() != 3 {
		t.Fatal(done, err, calls.Load())
	}
	consumed := inputGate(t, reopened, run.ID)
	if consumed.State != "consumed" || consumed.retryAck != nil {
		t.Fatal(consumed)
	}
	if _, err = reopened.AcceptInput(ctx, run.ID, gate.ID, ExternalInputAnswer{AnswerID: "repeated", EvidenceID: gate.EvidenceID, Value: json.RawMessage(`"approved"`)}); err == nil {
		t.Fatal("repeated accepted gate inherited authority")
	}
}
func TestPendingInputRetryCodecIsPrivateAndCannotBeSuppliedByNewGate(t *testing.T) {
	_, s, run, gate, _ := restoredPendingRetryFixture(t)
	if _, err := s.QueueResume(t.Context(), run.ID, "", true, 128); err != nil {
		t.Fatal(err)
	}
	original := readPendingRetry(t, s, gate.ID)
	if original == nil {
		t.Fatal("missing grant")
	}
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := loadInput(t.Context(), tx, gate.ID)
	tx.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := marshalInputGate(decoded)
	var copied ExternalInputGate
	if err = decodeInputGate(raw, &copied); err != nil || copied.retryAck == nil {
		t.Fatal(err)
	}
	public, _ := json.Marshal(copied)
	if bytes.Contains(public, []byte("pending_retry")) {
		t.Fatal("public JSON carries retry authority")
	}
	if err = json.Unmarshal(public, &copied); err != nil {
		t.Fatal(err)
	}
	// A new physical gate must get no private authority even if an internal copy
	// was supplied. Existing original gate lookup still returns its retained grant.
	decoded.StepID = "second"
	decoded.ID = actionHash([]any{decoded.RunID, decoded.JobID, decoded.StepID, decoded.Iteration})
	fresh, err := s.EnsureInputGate(t.Context(), decoded)
	if err != nil || fresh.retryAck != nil || readPendingRetry(t, s, fresh.ID) != nil {
		t.Fatal("copied grant reached new gate", fresh, err)
	}
}

func TestPendingInputRetryRejectsMissingForeignStaleMixedAndLaterGates(t *testing.T) {
	for _, injury := range []string{"missing", "foreign-origin", "stale-generation", "snapshot", "fingerprint", "evidence", "mixed", "consumed", "new-gate", "expired", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			_, s, run, gate, _ := restoredPendingRetryFixture(t)
			ctx := t.Context()
			if _, err := s.QueueResume(ctx, run.ID, "", true, 128); err != nil {
				t.Fatal(err)
			}
			answerGate(t, s, gate)
			switch injury {
			case "missing":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck = nil })
			case "foreign-origin":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck.Origin = "foreign" })
			case "stale-generation":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck.Generation++ })
			case "snapshot":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck.Snapshot = "foreign" })
			case "fingerprint":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck.Gates[0].Fingerprint = "foreign" })
			case "evidence":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.Answer.EvidenceID = "foreign" })
			case "mixed":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) {
					g.retryAck.Gates = append(g.retryAck.Gates, pendingInputRetryGate{ID: "foreign"})
				})
			case "consumed":
				if _, err := s.ConsumeInput(ctx, gate.ID); err != nil {
					t.Fatal(err)
				}
				if readPendingRetry(t, s, gate.ID) == nil {
					t.Fatal("legitimate ConsumeInput dropped private grant before queue")
				}
			case "new-gate":
				second := gate
				second.StepID = "later"
				second.ID = actionHash([]any{second.RunID, second.JobID, second.StepID, second.Iteration})
				g, err := s.EnsureInputGate(ctx, second)
				if err != nil {
					t.Fatal(err)
				}
				answerGate(t, s, g)
			case "expired":
				var raw []byte
				if err := s.db.QueryRow("SELECT snapshot FROM runs WHERE id=?", run.ID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var snap Snapshot
				if err := json.Unmarshal(raw, &snap); err != nil {
					t.Fatal(err)
				}
				d, err := CaptureCallerDeadline(1 << 62)
				if err != nil {
					t.Fatal(err)
				}
				d.EndNS = 1
				snap.CallerDeadline = d
				raw, err = json.Marshal(snap)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = s.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				if err := s.RequestCancel(ctx, run.ID); err != nil {
					t.Fatal(err)
				}
				if readPendingRetry(t, s, gate.ID) != nil {
					t.Fatal("cancellation retained private authority")
				}
			}
			err := s.QueueInputContinuations(ctx, 128)
			current, _, loadErr := s.Load(ctx, run.ID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			retry, retryErr := s.ExecutionRetry(ctx, run.ID, current.Generation)
			if retryErr != nil || retry {
				t.Fatal("injured gate inherited retry", injury, current, retry, retryErr)
			}
			if injury != "missing" && injury != "canceled" && err == nil {
				t.Fatal("injured original grant accepted", injury)
			}
		})
	}
}
func TestPendingInputRetryMissingOrFalseAcknowledgementCannotBypassRestore(t *testing.T) {
	for _, ack := range []string{"missing", "false"} {
		t.Run(ack, func(t *testing.T) {
			_, s, run, gate, _ := restoredPendingRetryFixture(t)
			if ack == "false" {
				if _, err := s.QueueResume(t.Context(), run.ID, "", false, 128); err == nil {
					t.Fatal("false acknowledgement cleared restore")
				}
			}
			answerGate(t, s, gate)
			if err := s.QueueInputContinuations(t.Context(), 128); err != nil {
				t.Fatal(err)
			}
			current, _, err := s.Load(t.Context(), run.ID)
			if err != nil || current.Generation != run.Generation || current.Status != RunStatusNeedsAttention || current.FailureClass != "restore_uncertainty" {
				t.Fatal(current, err)
			}
			if readPendingRetry(t, s, gate.ID) != nil {
				t.Fatal("missing/false manufactured grant")
			}
		})
	}
}
func TestPendingInputRetryBackupRestoreAndTransactionFailurePreserveGrant(t *testing.T) {
	_, s, run, gate, _ := restoredPendingRetryFixture(t)
	ctx := t.Context()
	if _, err := s.QueueResume(ctx, run.ID, "", true, 128); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(readPendingRetry(t, s, gate.ID))
	lock, err := ownership.Own(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	backup := filepath.Join(t.TempDir(), "grant.db")
	if err = s.Backup(ctx, backup, lock); err != nil {
		t.Fatal(err)
	}
	dir := s.Dir
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = RestoreDatabase(ctx, dir, backup, lock); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	after, _ := json.Marshal(readPendingRetry(t, restored, gate.ID))
	if !bytes.Equal(before, after) {
		t.Fatal("private grant changed through backup/restore")
	}
	// Restoration still requires an explicit acknowledgement for its newly
	// uncertain database. The preserved grant cannot autonomously clear it.
	if _, err = restored.QueueResume(ctx, run.ID, "", false, 128); err == nil {
		t.Fatal("second restore inherited ambient acknowledgement")
	}
	if _, err = restored.QueueResume(ctx, run.ID, "", true, 128); err != nil {
		t.Fatal(err)
	}
	answerGate(t, restored, gate)
	if _, err = restored.db.Exec("CREATE TRIGGER refuse_pending_retry_queue BEFORE INSERT ON executions BEGIN SELECT RAISE(ABORT,'queue fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if err = restored.QueueInputContinuations(ctx, 128); err == nil || !strings.Contains(err.Error(), "queue fixture") {
		t.Fatal(err)
	}
	if readPendingRetry(t, restored, gate.ID) == nil {
		t.Fatal("failed queue consumed original grant")
	}
	current, _, err := restored.Load(ctx, run.ID)
	if err != nil || current.Generation != run.Generation || current.Status != RunStatusWaiting {
		t.Fatal(current, err)
	}
	if _, err = restored.db.Exec("DROP TRIGGER refuse_pending_retry_queue"); err != nil {
		t.Fatal(err)
	}
	if err = restored.QueueInputContinuations(ctx, 128); err != nil {
		t.Fatal(err)
	}
	retry, err := restored.ExecutionRetry(ctx, run.ID, run.Generation+1)
	if err != nil || !retry {
		t.Fatal(retry, err)
	}
	if readPendingRetry(t, restored, gate.ID).UsedGeneration != run.Generation+1 {
		t.Fatal("successful queue failed to consume grant")
	}
}
func TestPendingInputRetryConcurrentAcknowledgementAnswerAndQueueAdmitsOnce(t *testing.T) {
	_, s, run, gate, _ := restoredPendingRetryFixture(t)
	ctx := t.Context()
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Go(func() { _, err := s.QueueResume(ctx, run.ID, "", true, 128); results <- err })
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if readPendingRetry(t, s, gate.ID) == nil {
		t.Fatal("concurrent ack lost grant")
	}
	answers := make(chan error, 2)
	for i := range 2 {
		wg.Go(func() {
			_, err := s.AcceptInput(ctx, run.ID, gate.ID, ExternalInputAnswer{AnswerID: []string{"first", "second"}[i], EvidenceID: gate.EvidenceID, Value: json.RawMessage(`"approved"`)})
			answers <- err
		})
	}
	wg.Wait()
	close(answers)
	accepted := 0
	for err := range answers {
		if err == nil {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatal("double accepted answer", accepted)
	}
	queued := make(chan error, 2)
	for range 2 {
		wg.Go(func() { queued <- s.QueueInputContinuations(ctx, 128) })
	}
	wg.Wait()
	close(queued)
	for err := range queued {
		if err != nil {
			t.Fatal(err)
		}
	}
	current, _, err := s.Load(ctx, run.ID)
	if err != nil || current.Generation != run.Generation+1 {
		t.Fatal(current, err)
	}
	retry, err := s.ExecutionRetry(ctx, run.ID, current.Generation)
	if err != nil || !retry || readPendingRetry(t, s, gate.ID).UsedGeneration != current.Generation {
		t.Fatal(retry, err)
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM executions WHERE run_id=?", run.ID).Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
}

const pendingRetryOrderedRoot = `jobs: {review: {uses: workflows/child.yml, for-each: {items: [{id: original}], key: item.id}}}`
const pendingRetryOrderedChild = `on: {workflow_call: {}}
jobs:
  decide:
    steps:
      - {id: before, uses: agent/run, with: {prompt: before, agent: a.yaml}}
      - {id: manual, uses: input/wait, with: {prompt: Approve this original local split only, evidence-id: original-manual-plan, payload: {kind: manual_split_proposal, plan_digest: original-plan}}}
      - {id: after, uses: agent/run, with: {prompt: approved-local-split, agent: a.yaml}}
`

func TestPendingInputRetryOriginalOrderedChildCompletesAfterActualRestoredManualGate(t *testing.T) {
	e, s, run, gate, calls := restoredPendingRetryFixture(t, pendingRetryOrderedRoot, pendingRetryOrderedChild)
	ctx := t.Context()
	if calls.Load() != 1 || gate.RunID == run.ID || gate.EvidenceID != "original-manual-plan" {
		t.Fatal(gate, calls.Load())
	}
	_, childSnapshot, err := s.Load(ctx, gate.RunID)
	if err != nil {
		t.Fatal(err)
	}
	_, beforeSnapshot, err := s.Load(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.QueueResume(ctx, run.ID, "", true, 128); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AcceptInput(ctx, run.ID, gate.ID, ExternalInputAnswer{AnswerID: "foreign", EvidenceID: "other-plan", Value: json.RawMessage(`{"decision":"approve","plan_digest":"original-plan"}`)}); err == nil {
		t.Fatal("foreign manual evidence accepted")
	}
	accepted, err := s.AcceptInput(ctx, run.ID, gate.ID, ExternalInputAnswer{AnswerID: "original-manual-answer", EvidenceID: gate.EvidenceID, Value: json.RawMessage(`{"decision":"approve","plan_digest":"original-plan"}`)})
	if err != nil || accepted.State != "accepted" {
		t.Fatal(accepted, err)
	}
	if err = s.QueueInputContinuations(ctx, 128); err != nil {
		t.Fatal(err)
	}
	retry, err := s.ExecutionRetry(ctx, run.ID, run.Generation+1)
	if err != nil || !retry {
		t.Fatal(retry, err)
	}
	done, err := nativeTestExecutor(t, e).Resume(ctx, run.ID, nil, retry)
	if err != nil || done.Status != RunStatusSucceeded || calls.Load() != 2 {
		t.Fatal("restored original ordered item blocked/replayed", done, err, calls.Load())
	}
	items := done.Jobs["review"].Items
	if len(items) != 1 || items[0].ChildID != gate.RunID || items[0].Attempt != 1 {
		t.Fatal("original ordered attempt replaced", items)
	}
	_, retainedChild, err := s.Load(ctx, gate.RunID)
	if err != nil || !JSONValuesEqual(childSnapshot.NativePlan, retainedChild.NativePlan) {
		t.Fatal("original child native binding changed", err)
	}
	gates, err := s.Inputs(ctx, run.ID)
	if err != nil || len(gates) != 1 || gates[0].ID != gate.ID {
		t.Fatal("original manual gate replaced", gates, err)
	}
	_, afterSnapshot, err := s.Load(ctx, run.ID)
	if err != nil || !JSONValuesEqual(beforeSnapshot.CallerDeadline, afterSnapshot.CallerDeadline) {
		t.Fatal("original caller end replaced", err)
	}
	gate = inputGate(t, s, run.ID)
	if gate.State != "consumed" || gate.retryAck != nil {
		t.Fatal(gate)
	}
}
func TestPendingInputRetryAcknowledgementWriteFailureAndCanceledContextRollBack(t *testing.T) {
	_, s, run, gate, _ := restoredPendingRetryFixture(t)
	ctx := t.Context()
	if _, err := s.db.Exec("CREATE TRIGGER refuse_pending_retry_write BEFORE UPDATE ON input_gates BEGIN SELECT RAISE(ABORT,'grant fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueueResume(ctx, run.ID, "", true, 128); err == nil || !strings.Contains(err.Error(), "grant fixture") {
		t.Fatal(err)
	}
	current, _, err := s.Load(ctx, run.ID)
	if err != nil || current.Status != RunStatusNeedsAttention || current.FailureClass != "restore_uncertainty" || readPendingRetry(t, s, gate.ID) != nil {
		t.Fatal("failed ack changed original", current, err)
	}
	if _, err = s.db.Exec("DROP TRIGGER refuse_pending_retry_write"); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.QueueResume(canceled, run.ID, "", true, 128); err == nil {
		t.Fatal("canceled acknowledgement committed")
	}
	if readPendingRetry(t, s, gate.ID) != nil {
		t.Fatal("canceled acknowledgement leaked grant")
	}
	if err = s.RequestCancel(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.QueueResume(ctx, run.ID, "", true, 128); err == nil {
		t.Fatal("canceled gate reacquired retry authority")
	}
}

func TestPendingInputRetryRestoredChildRequiresExactConsumedAuthorityAndNoUnknownEffects(t *testing.T) {
	for _, injury := range []string{"valid", "plain-retry-bool", "foreign-origin", "stale-generation", "snapshot", "answer", "new-gate", "consumed-gate", "execution-retry-false", "unknown-step", "unknown-attempt", "false-retry", "stale-owner", "foreign-fence"} {
		t.Run(injury, func(t *testing.T) {
			e, s, run, gate, calls := restoredPendingRetryFixture(t, pendingRetryOrderedRoot, pendingRetryOrderedChild)
			ctx := t.Context()
			if _, err := s.QueueResume(ctx, run.ID, "", true, 128); err != nil {
				t.Fatal(err)
			}
			answerGate(t, s, gate)
			if err := s.QueueInputContinuations(ctx, 128); err != nil {
				t.Fatal(err)
			}
			child, _, err := s.Load(ctx, gate.RunID)
			if err != nil {
				t.Fatal(err)
			}
			req := RunRequest{runID: run.ID, Metadata: map[string]any{"origin_run_id": run.ID}, RetryUncertain: true}
			switch injury {
			case "plain-retry-bool":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck = nil })
			case "foreign-origin":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck.Origin = "foreign" })
			case "stale-generation":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck.UsedGeneration++ })
			case "snapshot":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.retryAck.Snapshot = "foreign" })
			case "answer":
				mutatePendingRetry(t, s, gate.ID, func(g *ExternalInputGate) { g.Answer.Value = json.RawMessage(`"different"`) })
			case "new-gate":
				copied := gate
				copied.StepID = "later"
				copied.ID = actionHash([]any{copied.RunID, copied.JobID, copied.StepID, copied.Iteration})
				if _, err = s.EnsureInputGate(ctx, copied); err != nil {
					t.Fatal(err)
				}
			case "consumed-gate":
				if _, err = s.ConsumeInput(ctx, gate.ID); err != nil {
					t.Fatal(err)
				}
			case "execution-retry-false":
				if _, err = s.db.Exec("UPDATE executions SET retry_uncertain=0 WHERE run_id=?", run.ID); err != nil {
					t.Fatal(err)
				}
			case "unknown-step":
				job := child.Jobs["decide"]
				step := job.Steps["before"]
				step.Status = RunStatusNeedsAttention
				step.FailureClass = "owner_loss"
				job.Steps["before"] = step
				for i := range job.Iterations {
					job.Iterations[i].Steps["before"] = step
				}
				child.Jobs["decide"] = job
				if err = s.Save(ctx, child); err != nil {
					t.Fatal(err)
				}
			case "unknown-attempt":
				if _, _, err = s.Begin(ctx, child.ID, "decide", "after", 1, true); err != nil {
					t.Fatal(err)
				}
			case "false-retry":
				req.RetryUncertain = false
			case "stale-owner", "foreign-fence":
				current, _, loadErr := s.Load(ctx, run.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				current.Status = RunStatusRunning
				if err = s.Claim(ctx, current, RunStatusQueued); err != nil {
					t.Fatal(err)
				}
				if injury == "stale-owner" {
					current.Owner = "stale-owner"
				} else {
					// A valid owner of another actual admission must not confer
					// this original root's consumed retry authority.
					current, err = e.Prepare(ctx, RunRequest{Ref: "workflows/main.yml"})
					if err != nil {
						t.Fatal(err)
					}
					current.Status = RunStatusRunning
					if err = s.Claim(ctx, current, RunStatusQueued); err != nil {
						t.Fatal(err)
					}
				}
				ctx = fenceContext(ctx, current)
			}
			safe, err := e.inputSuspension(ctx, child, nil, req)
			if injury == "stale-owner" || injury == "foreign-fence" {
				if err == nil || safe {
					t.Fatal("foreign/stale execution fence accepted", safe, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if safe != (injury == "valid") || calls.Load() != 1 {
				t.Fatal("restored child proof broadened authority", safe, injury, calls.Load())
			}
		})
	}
}

func TestPendingInputRetryCapturedOrderedOccurrenceSurvivesRestore(t *testing.T) {
	child := `on: {workflow_call: {}}
jobs:
  decide:
    steps:
      - {id: before, argv: [fixture-before]}
      - {id: manual, uses: input/wait, with: {prompt: Approve original captured plan only, evidence-id: captured-original-plan}}
      - {id: after, argv: [fixture-after]}
`
	e, s, _, boundary, req := envelopeBoundFixture(t, pendingRetryOrderedRoot, child)
	// This fixture uses only the existing closed command boundary. No worker
	// factory is needed, including after the real database restore.
	e.BeforeFinalize = nil
	e.Workers = &WorkerManager{}
	ctx := t.Context()
	tick, err := helperMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	req.callerDeadline, err = CaptureCallerDeadline(tick + 30_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	run, err := e.Run(ctx, req)
	if err != nil || run.Status != RunStatusWaiting || boundary.calls != 1 {
		t.Fatal(run, err, boundary.calls)
	}
	gate := inputGate(t, s, run.ID)
	_, snapshot, err := s.Load(ctx, gate.RunID)
	if err != nil || snapshot.NativePlan == nil || snapshot.NativePlan.Occurrence == nil {
		t.Fatal("missing original captured child occurrence", err)
	}
	var original []byte
	if err = s.db.QueryRow("SELECT snapshot FROM runs WHERE id=?", gate.RunID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	lock, err := ownership.Own(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	backup := filepath.Join(t.TempDir(), "captured.db")
	if err = s.Backup(ctx, backup, lock); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = RestoreDatabase(ctx, s.Dir, backup, lock); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenSQLite(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	e.Store = restored
	if err = e.ConfigureNativePlanVerification(); err != nil {
		t.Fatal(err)
	}
	if _, err = restored.QueueResume(ctx, run.ID, "", true, 128); err != nil {
		t.Fatal(err)
	}
	answerGate(t, restored, gate)
	if err = restored.QueueInputContinuations(ctx, 128); err != nil {
		t.Fatal(err)
	}
	retry, err := restored.ExecutionRetry(ctx, run.ID, run.Generation+1)
	if err != nil || !retry {
		t.Fatal(retry, err)
	}
	done, err := e.Resume(ctx, run.ID, nil, retry)
	if err != nil || done.Status != RunStatusSucceeded || boundary.calls != 2 {
		t.Fatal(done, err, boundary.calls)
	}
	items := done.Jobs["review"].Items
	if len(items) != 1 || items[0].Attempt != 1 || items[0].ChildID != gate.RunID {
		t.Fatal("captured physical child replaced", items)
	}
	var retained []byte
	if err = restored.db.QueryRow("SELECT snapshot FROM runs WHERE id=?", gate.RunID).Scan(&retained); err != nil || !bytes.Equal(original, retained) {
		t.Fatal("original occurrence/private witness/source/end changed", err)
	}
	gates, err := restored.Inputs(ctx, run.ID)
	if err != nil || len(gates) != 1 || gates[0].ID != gate.ID || gates[0].State != "consumed" {
		t.Fatal(gates, err)
	}
	events, err := restored.Events(ctx, run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal(struct {
		Gates  []ExternalInputGate
		Events []Event
	}{gates, events})
	if err != nil || bytes.Contains(public, []byte("pending_retry_uncertain")) || bytes.Contains(public, []byte("used_generation")) || bytes.Contains(public, []byte("accepted_answers")) {
		t.Fatal("private authority leaked to public projection", err)
	}
}

func TestPendingInputRetryOneAdmissionPreservesBothOriginalOrderedGates(t *testing.T) {
	root := `jobs:
  first: {uses: workflows/child.yml, for-each: {items: [{id: first}], key: item.id}}
  second: {uses: workflows/child.yml, for-each: {items: [{id: second}], key: item.id}}
`
	e, s, run, _, calls := restoredPendingRetryFixture(t, root, pendingRetryOrderedChild)
	ctx := t.Context()
	gates, err := s.Inputs(ctx, run.ID)
	if err != nil || len(gates) != 2 || calls.Load() != 2 {
		t.Fatal(gates, err, calls.Load())
	}
	if _, err = s.QueueResume(ctx, run.ID, "", true, 128); err != nil {
		t.Fatal(err)
	}
	for _, g := range gates {
		answerGate(t, s, g)
	}
	if err = s.QueueInputContinuations(ctx, 128); err != nil {
		t.Fatal(err)
	}
	retry, err := s.ExecutionRetry(ctx, run.ID, run.Generation+1)
	if err != nil || !retry {
		t.Fatal(retry, err)
	}
	done, err := nativeTestExecutor(t, e).Resume(ctx, run.ID, nil, retry)
	if err != nil || done.Status != RunStatusSucceeded || calls.Load() != 4 {
		t.Fatal(done, err, calls.Load())
	}
	for _, job := range done.Jobs {
		if len(job.Items) != 1 || job.Items[0].Attempt != 1 {
			t.Fatal("original ordered attempt replaced", job.Items)
		}
		found := false
		for _, g := range gates {
			found = found || job.Items[0].ChildID == g.RunID
		}
		if !found {
			t.Fatal("original physical child replaced", job.Items)
		}
	}
	after, err := s.Inputs(ctx, run.ID)
	if err != nil || len(after) != 2 {
		t.Fatal(after, err)
	}
	for _, g := range after {
		if g.State != "consumed" || g.retryAck != nil {
			t.Fatal("original gate failed to consume once", g)
		}
	}
}
