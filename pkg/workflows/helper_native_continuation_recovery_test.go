package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestHelperNativeContinuationOriginalAliasAndClosedRecovery(t *testing.T) {
	for _, retained := range []bool{false, true} {
		t.Run(fmt.Sprintf("source-retained-session-%t", retained), func(t *testing.T) {
			var observed *HelperNativeContinuationEvidence
			refused := false
			rpcCalls := 0
			e, store, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				// This case proves the original alias once. Later native execution
				// remains real; repeated fresh observations and decreasing budgets
				// belong to TestHelperNativeContinuationActualRepeatCurrentBudget.
				if observed != nil {
					return nil
				}
				rpcCalls++
				out, err := continuationRPC(ctx, s, ac)
				if err != nil {
					refused = true
					return err
				}
				if observed == nil {
					observed = out
				}
				return nil
			})
			if retained {
				preparePositiveContinuationFixture(t, e)
				// Source-only alias coverage: the test owns the live WorkerManager until
				// its registered cleanup. It deliberately retains the idle session rather
				// than configuring terminal StopRun. No SQL flag is reopened or allowance
				// reset. This is not public recovery qualification for a closed worker.
				e.BeforeFinalize = nil
			}
			if _, err := store.db.Exec(`CREATE TRIGGER continuation_lost_completion BEFORE UPDATE OF status ON attempts WHEN OLD.job_id='initial' AND OLD.step_id='task' AND NEW.status='succeeded' BEGIN SELECT RAISE(ABORT,'fixture lost native completion'); END`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run, err := e.Run(ctx, req)
			if err == nil || run == nil || observed != nil {
				t.Fatal("missing original completion fault", err, observed)
			}
			if _, err = store.db.Exec("DROP TRIGGER continuation_lost_completion"); err != nil {
				t.Fatal(err)
			}
			resumed, err := e.Resume(ctx, run.ID, nil, true)
			if !retained {
				if err == nil || observed != nil || !refused {
					t.Fatal("closed original session granted continuation", err, observed, refused)
				}
				return
			}
			if err != nil || resumed == nil || resumed.Status != RunStatusSucceeded || observed == nil {
				t.Fatal("actual original alias recovery", err, observed)
			}
			if rpcCalls != 1 {
				t.Fatal("alias proof must use its first successful original observation", rpcCalls)
			}
			if observed.Original.SelectedAttemptID == observed.Original.MessageOwnerAttemptID || observed.Original.Generation >= observed.CurrentRun.RuntimeOwner.Generation || observed.Worker.RemainingTurns != 4 {
				t.Fatal("historical original alias/budget rewritten", observed)
			}
		})
	}
}

func TestHelperNativeContinuationCapturedEdgeAndFrameBounds(t *testing.T) {
	checked := false
	e, _, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if checked {
			return nil
		}
		checked = true
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		view, err := s.nativeContinuationView(ctx, invocation)
		if err != nil {
			return err
		}
		selection, err := selectNativeContinuation(ctx, view)
		if err != nil {
			return err
		}
		// Every injury starts from actual fully verified interpreter-created
		// family bytes. These private copies exercise source association alone;
		// no mutated copy is supplied as trusted SQL or authority to the reader.
		for _, kind := range []string{"parent", "physical-iteration", "producer-expression", "producer-needs", "producer-call", "future-agent", "future-turns", "future-output", "round", "claim"} {
			copyView := *view
			copyFamily := *view.family
			copyView.family = &copyFamily
			copyFamily.rows = map[string]nativePlanFamilyCheckpoint{}
			for id, row := range view.family.rows {
				copyFamily.rows[id] = row
			}
			_, snap, err := copyView.checkpoint(ac.RunID)
			if err != nil {
				return err
			}
			id := ac.RunID
			switch kind {
			case "parent":
				snap.ReusableInvocation.ParentRunID = "foreign"
			case "physical-iteration":
				snap.ReusableInvocation.Iteration++
			case "round":
				snap.Inputs["round"] = json.Number("99")
			case "claim":
				snap.Inputs["claim"] = "foreign"
			case "future-agent", "future-turns", "future-output":
				job := snap.Definitions[selection.next.Workflow].Jobs[selection.next.JobID]
				switch kind {
				case "future-agent":
					job.Steps[0].With["agent"] = "agent_foreign"
				case "future-turns":
					job.Steps[0].With["turns"] = 6
				case "future-output":
					job.Steps[0].With["output"] = map[string]any{"schema": map[string]any{"type": "string"}, "repair-attempts": 0}
				}
				snap.Definitions[selection.next.Workflow].Jobs[selection.next.JobID] = job
			default:
				id = snap.ReusableInvocation.ParentRunID
				_, snap, err = copyView.checkpoint(id)
				if err != nil {
					return err
				}
				job := snap.Definitions["workflows/main.yml"].Jobs["checklist"]
				switch kind {
				case "producer-expression":
					job.With["agent"] = "${{ inputs.agent }}"
				case "producer-needs":
					job.Needs = nil
				case "producer-call":
					producer := snap.Definitions["workflows/main.yml"].Jobs["native"]
					producer.Uses = "workflows/foreign.yml"
					snap.Definitions["workflows/main.yml"].Jobs["native"] = producer
				}
				snap.Definitions["workflows/main.yml"].Jobs["checklist"] = job
			}
			row := copyFamily.rows[id]
			row.snapshot, err = json.Marshal(snap)
			if err != nil {
				return err
			}
			copyFamily.rows[id] = row
			selected, selectErr := selectNativeContinuation(ctx, &copyView)
			if selectErr == nil {
				frame, err := s.store.nativeContinuationFrame(ctx, view, selection)
				if err != nil {
					return err
				}
				_, selectErr = s.projectNativeContinuation(ctx, &copyView, selected, frame)
			}
			if selectErr == nil {
				return fmt.Errorf("accepted captured association injury %s", kind)
			}
		}

		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal("actual source/frame controls", err, checked)
	}
}

// Source association and actual SQL row overflow are independent injuries. Each
// runs the original admitted interpreter with its own unchanged 15s context;
// one slow setup cannot consume the other proof's remaining caller allowance.
func TestHelperNativeContinuationJournalFrameBounds(t *testing.T) {
	var stages []string
	var began, originalEnd time.Time
	mark := func(label string) {
		if len(stages) < 32 {
			stages = append(stages, fmt.Sprintf("%s elapsed=%s remaining=%s", label, time.Since(began), time.Until(originalEnd)))
		}
	}
	checked := false
	e, _, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if checked {
			return nil
		}
		checked = true
		mark("callback-entry")
		defer func() { mark("callback-return") }()
		mark("view-begin")
		view, err := s.nativeContinuationView(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
		if err != nil {
			return err
		}
		mark("view-end")
		if _, err = selectNativeContinuation(ctx, view); err != nil {
			return err
		}
		mark("selection-end")
		// Actual durable row overflow is refused rather than partially projecting
		// a matching subset. These disposable rows never enter native execution.
		tx, err := s.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		mark("transaction-begin")
		statement, err := tx.PrepareContext(ctx, "INSERT INTO attempts VALUES(?,?,?,?,?,?,?,?)")
		if err != nil {
			tx.Rollback()
			return err
		}
		mark("statement-prepared")
		inserted := 0
		for index := 0; index < MaxHelperFiles; index++ {
			id := fmt.Sprintf("continuation-overflow-%d", index)
			a := Attempt{ID: id, RunID: ac.RunID, JobID: "overflow", StepID: "overflow", Iteration: 1, Number: index + 1, Status: RunStatusFailed}
			raw, _ := json.Marshal(a)
			if _, err = statement.ExecContext(ctx, id, ac.RunID, a.JobID, a.StepID, 1, index+1, a.Status, raw); err != nil {
				_ = statement.Close()
				tx.Rollback()
				return err
			}
			inserted++
		}
		mark(fmt.Sprintf("population-end inserted=%d", inserted))
		if err = statement.Close(); err != nil {
			tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		mark("commit-end")
		mark("overflow-rpc-begin")
		code, body, readErr := continuationJournalOverflowRPC(ctx, s, ac)
		mark(fmt.Sprintf("overflow-rpc-end code=%d body=%.512q err=%.512s ctx=%v", code, body, fmt.Sprint(readErr), ctx.Err()))
		_, err = s.store.db.ExecContext(context.WithoutCancel(ctx), "DELETE FROM attempts WHERE job_id='overflow' AND run_id=?", ac.RunID)
		if err != nil {
			return err
		}
		mark("cleanup-delete-end")
		if readErr != nil {
			return readErr
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	began = time.Now()
	originalEnd, _ = ctx.Deadline()
	defer func() { t.Logf("AW383 candidate stages: %v", stages) }()
	mark("run-begin")
	run, err := e.Run(ctx, req)
	mark(fmt.Sprintf("run-end err=%.512s", fmt.Sprint(err)))
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal("actual journal frame bound", err, checked)
	}
}

// This oracle distinguishes the intended real SQL frame rejection from expiry,
// transport, policy or identity refusal. It does not grant execution authority.
func requireContinuationJournalOverflow(ctx context.Context, code int, raw []byte, transport error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if transport != nil {
		return transport
	}
	var fields map[string]json.RawMessage
	var response struct {
		Error string `json:"error"`
	}
	if code != http.StatusConflict || nativePlanStrictJSON(raw, &response) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 1 || fields["error"] == nil || response.Error != "native continuation journal exceeds bounds" {
		return fmt.Errorf("expected exact journal frame bound: HTTP %d %.512s", code, raw)
	}
	return ctx.Err()
}

func continuationJournalOverflowRPC(ctx context.Context, s *taskStateService, ac ActionContext) (int, []byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	capability, revoke, err := s.capability(ctx, "execute", ac)
	if err != nil {
		return 0, nil, err
	}
	defer revoke()
	code, raw, err := nativeDependencyRPC(ctx, s, capability.Token, nativeContinuationQuery)
	return code, raw, requireContinuationJournalOverflow(ctx, code, raw, err)
}

func TestContinuationJournalFrameOverflowOracle(t *testing.T) {
	valid := []byte(`{"error":"native continuation journal exceeds bounds"}`)
	if err := requireContinuationJournalOverflow(t.Context(), http.StatusConflict, valid, nil); err != nil {
		t.Fatal(err)
	}
	for _, injury := range []string{"success", "other-reason", "malformed", "additional", "duplicate", "case", "transport", "canceled"} {
		t.Run(injury, func(t *testing.T) {
			ctx, code, raw := t.Context(), http.StatusConflict, valid
			var transport error
			switch injury {
			case "success":
				code = http.StatusOK
			case "other-reason":
				raw = []byte(`{"error":"native continuation ownership or source changed"}`)
			case "malformed":
				raw = []byte(`{"error":`)
			case "additional":
				raw = []byte(`{"error":"native continuation journal exceeds bounds","other":true}`)
			case "duplicate":
				raw = []byte(`{"error":"native continuation journal exceeds bounds","error":"native continuation journal exceeds bounds"}`)
			case "case":
				raw = []byte(`{"Error":"native continuation journal exceeds bounds"}`)
			case "transport":
				transport = fmt.Errorf("actual transport error")
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if err := requireContinuationJournalOverflow(ctx, code, raw, transport); err == nil {
				t.Fatal("accepted foreign overflow error", injury)
			}
		})
	}
}
