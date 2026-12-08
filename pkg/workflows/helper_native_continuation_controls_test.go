package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHelperNativeContinuationClosedRequestAndPhases(t *testing.T) {
	for _, raw := range []string{`{}`, `{"operation":"get_current_native_continuation_v1","agent":"agent_a"}`, `{"operation":"get_current_native_continuation_v1","round":1}`, `{"operation":"get_current_native_continuation_v1"} {}`, `{"operation":true}`, `{"operation":"get_current_native_dependency_v2"}`, `{"Operation":"get_current_native_continuation_v1"}`, `{"operation":"get_current_native_continuation_v1","operation":"get_current_native_continuation_v1"}`} {
		if decodeHelperNativeContinuation([]byte(raw)) == nil {
			t.Fatalf("accepted selector/invalid frame %s", raw)
		}
	}
	if err := decodeHelperNativeContinuation([]byte(nativeContinuationQuery)); err != nil {
		t.Fatal(err)
	}
	checked := false
	e, _, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if checked {
			return nil
		}
		checked = true
		counts := func() ([]int, error) {
			values := []int{}
			for _, table := range []string{"events", "runs", "attempts", "action_attempts", "workers", "messages", "usage_invocations", "usage_observations", "task_state_requests"} {
				var n int
				if err := s.store.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
					return nil, err
				}
				values = append(values, n)
			}
			return values, nil
		}
		before, err := counts()
		if err != nil {
			return err
		}
		for _, phase := range []string{"execute", "validate_checkpoint", "reconcile"} {
			cap, revoke, err := s.capability(ctx, phase, ac)
			if err != nil {
				return err
			}
			code, raw, err := nativeDependencyRPC(ctx, s, cap.Token, nativeContinuationQuery)
			if err != nil || code != 200 {
				revoke()
				return fmt.Errorf("%s: %d %s %v", phase, code, raw, err)
			}
			var out map[string]any
			if json.Unmarshal(raw, &out) != nil || out["execution_authority"] != "none" || strings.Contains(string(raw), "opaque-claim") || strings.Contains(string(raw), "Check the previous report") || strings.Contains(string(raw), "session-agent_") {
				revoke()
				return fmt.Errorf("private data or authority leaked")
			}
			revoke()
			code, _, err = nativeDependencyRPC(ctx, s, cap.Token, nativeContinuationQuery)
			if err != nil || code != 401 {
				return fmt.Errorf("revoked capability: %d %v", code, err)
			}
		}
		cap, revoke, err := s.capability(ctx, "bindings", ac)
		if err != nil {
			return err
		}
		defer revoke()
		code, _, err := nativeDependencyRPC(ctx, s, cap.Token, nativeContinuationQuery)
		if err != nil || code != 409 {
			return fmt.Errorf("preadmission binding borrowed physical attempt: %d %v", code, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		dead, undo, err := s.capability(canceled, "execute", ac)
		if err != nil {
			cancel()
			return err
		}
		defer undo()
		cancel()
		code, _, err = nativeDependencyRPC(ctx, s, dead.Token, nativeContinuationQuery)
		if err != nil || code != 401 {
			return fmt.Errorf("canceled capability: %d %v", code, err)
		}
		expired, expire := context.WithDeadline(ctx, time.Now().Add(-time.Nanosecond))
		defer expire()
		if out, err := s.readHelperNativeContinuation(expired, &helperInvocation{helperCoordinate(ac), "execute"}); out != nil || err == nil {
			return fmt.Errorf("expired original context returned continuation")
		}
		after, err := counts()
		if err != nil {
			return err
		}
		if fmt.Sprint(before) != fmt.Sprint(after) {
			return fmt.Errorf("readonly continuation added durable work: %v %v", before, after)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal("closed actual helper", err, checked)
	}
}

func TestHelperNativeContinuationDurableInjuries(t *testing.T) {
	injuries := []struct{ name, table, path, value string }{
		{"exhausted", "workers", "$.remaining_turns", "0"},
		{"ceiling", "workers", "$.remaining_turns", "6"},
		{"closed", "workers", "$.status", `'closed'`},
		{"active", "workers", "$.status", `'running'`},
		{"uncertain", "workers", "$.skill_turn_uncertain", "json('true')"},
		{"definition", "workers", "$.agent_definition.bytes", `'changed'`},
		{"effort", "workers", "$.agent_definition.model_reasoning_effort", `'high'`},
		{"policy", "workers", "$.agent_definition.native_policy", `json('{"mode":"foreign"}')`},
		{"session", "workers", "$.session_id", `'foreign-session'`},
		{"role", "workers", "$.role", `'claude'`},
		{"failure", "workers", "$.failure_class", `'execution'`},
		{"message-model", "messages", "$.model", `'foreign'`},
		{"message-prompt", "messages", "$.prompt", `'foreign'`},
		{"message-input", "messages", "$.input.exact", "1"},
		{"message-output", "messages", "$.output.schema.type", `'string'`},
		{"message-generation", "messages", "$.execution_generation", "0"},
		{"message-alias", "messages", "$.task_attempt_id", `'foreign'`},
		{"message-unsafe", "messages", "$.unsafe_failure_class", `'integrity'`},
		{"message-repair", "messages", "$.repair_only", "json('true')"},
		{"message-unrequested-policy", "messages", "$.result.task_policy", `json('{"agent":"forged"}')`},
		{"usage-unfinished", "usage_invocations", "$.finished", "json('false')"},
		{"usage-owner", "usage_invocations", "$.worker_id", `'foreign'`},
	}
	for _, injury := range injuries {
		t.Run(injury.name, func(t *testing.T) {
			checked := false
			e, _, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				if checked {
					return nil
				}
				checked = true
				baseline, err := continuationRPC(ctx, s, ac)
				if err != nil {
					return err
				}
				id := baseline.Agent
				if injury.table != "workers" {
					id = baseline.Original.InvocationID
				}
				var original any
				if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM "+injury.table+" WHERE id=?", id).Scan(&original); err != nil {
					return err
				}
				if _, err = s.store.db.ExecContext(ctx, "UPDATE "+injury.table+" SET record=json_set(record,?,"+injury.value+") WHERE id=?", injury.path, id); err != nil {
					return err
				}
				_, readErr := continuationRPC(ctx, s, ac)
				_, restoreErr := s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE "+injury.table+" SET record=? WHERE id=?", original, id)
				if restoreErr != nil {
					return restoreErr
				}
				if readErr == nil {
					return fmt.Errorf("accepted actual SQL injury %s", injury.name)
				}
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run, err := e.Run(ctx, req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
				t.Fatal("restored injury", err, checked)
			}
		})
	}
}

type nativeContinuationReadEngine struct {
	*nativeDependencyOccurrenceEngine
	mu    sync.Mutex
	after func(context.Context, Run) error
}

func (e *nativeContinuationReadEngine) setAfter(f func(context.Context, Run) error) {
	e.mu.Lock()
	e.after = f
	e.mu.Unlock()
}
func (e *nativeContinuationReadEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := e.envelopeExecutionEngine.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	e.mu.Lock()
	f := e.after
	e.mu.Unlock()
	if f != nil {
		return f(ctx, run)
	}
	return nil
}

func TestHelperNativeContinuationFinalFrameRefusesConcurrentWrites(t *testing.T) {
	runCase := func(kind string) {
		t.Run(kind, func(t *testing.T) {
			var verifier *nativeContinuationReadEngine
			checked := false
			e, _, _, req := nativeContinuationFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				if checked {
					return nil
				}
				checked = true
				calls, rootProofs := 0, 0
				verifier.setAfter(func(_ context.Context, run Run) error {
					calls++
					if run.ID == run.OriginID {
						rootProofs++
					}
					return nil
				})
				baseline, err := continuationRPC(ctx, s, ac)
				verifier.setAfter(nil)
				if err != nil {
					return err
				}
				if calls < 2 || rootProofs != 2 {
					return fmt.Errorf("entry/final source proofs differ: callbacks=%d root-proofs=%d", calls, rootProofs)
				}
				capCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				cap, revoke, err := s.capability(capCtx, "execute", ac)
				if err != nil {
					return err
				}
				defer revoke()
				count, changed := 0, false
				var original any
				installed := s.store.nativePlanVerifier()
				table, id, column := "workers", baseline.Agent, "record"
				query := `UPDATE workers SET record=json_set(record,'$.remaining_turns',remaining_turns) WHERE id=?`
				switch kind {
				case "worker":
					query = `UPDATE workers SET record=json_set(record,'$.remaining_turns',3) WHERE id=?`
				case "message":
					table, id = "messages", baseline.Original.InvocationID
					query = `UPDATE messages SET record=json_set(record,'$.input.exact',1) WHERE id=?`
				case "usage":
					table, id = "usage_invocations", baseline.Original.InvocationID
					query = `UPDATE usage_invocations SET record=json_set(record,'$.finished',json('false')) WHERE id=?`
				case "helper":
					table, id = "action_attempts", ac.AttemptID
					query = `UPDATE action_attempts SET record=json_set(record,'$.input.claim','changed') WHERE attempt_id=?`
				case "owner":
					table, id, column = "runs", baseline.CurrentRun.RuntimeOwner.RunID, "generation"
					query = `UPDATE runs SET generation=generation+1 WHERE id=?`
				case "source":
					table, id, column = "runs", ac.RunID, "snapshot"
					query = `UPDATE runs SET snapshot=json_set(snapshot,'$.inputs.claim','changed') WHERE id=?`
				}
				key := "id"
				if table == "action_attempts" {
					key = "attempt_id"
				}
				if kind != "cancel" && kind != "current-policy" && kind != "installed-policy" {
					if err = s.store.db.QueryRowContext(ctx, "SELECT "+column+" FROM "+table+" WHERE "+key+"=?", id).Scan(&original); err != nil {
						return err
					}
				}
				verifier.setAfter(func(context.Context, Run) error {
					count++
					target := calls
					if kind == "current-policy" || kind == "installed-policy" {
						target = calls / 2
					}
					if count == target {
						changed = true
						if kind == "current-policy" {
							verifier.denied = true
							return nil
						}
						if kind == "installed-policy" {
							s.store.nativePlanMu.Lock()
							s.store.nativePlanEngine = NativePlanVerifierFunc(func(context.Context, *NativePlanCapture, json.RawMessage, Run, Snapshot) error {
								return fmt.Errorf("fixture installed policy revoked")
							})
							s.store.nativePlanMu.Unlock()
							return nil
						}
						if kind == "cancel" {
							cancel()
							return nil
						}
						_, err := s.store.db.ExecContext(ctx, query, id)
						return err
					}
					return nil
				})
				code, raw, readErr := nativeDependencyRPC(ctx, s, cap.Token, nativeContinuationQuery)
				verifier.setAfter(nil)
				verifier.denied = false
				s.store.nativePlanMu.Lock()
				s.store.nativePlanEngine = installed
				s.store.nativePlanMu.Unlock()
				if changed && kind != "cancel" && kind != "current-policy" && kind != "installed-policy" {
					if _, err = s.store.db.ExecContext(context.WithoutCancel(ctx), "UPDATE "+table+" SET "+column+"=? WHERE "+key+"=?", original, id); err != nil {
						return err
					}
				}
				if !changed || readErr != nil || code != http.StatusConflict {
					return fmt.Errorf("final %s write not refused: changed=%t HTTP%d %s %v", kind, changed, code, raw, readErr)
				}
				return nil
			})
			verifier = &nativeContinuationReadEngine{nativeDependencyOccurrenceEngine: e.Agents.(*nativeDependencyOccurrenceEngine)}
			e.Agents = verifier
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			run, err := e.Run(ctx, req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
				t.Fatal("final write fixture", err, checked)
			}
		})
	}
	// Each case owns its store and executor. Join two complete subtests here
	// so the top-level timing includes their execution and fixture cleanup.
	limit := make(chan struct{}, 2)
	var cases sync.WaitGroup
	for _, kind := range []string{"worker", "message", "usage", "helper", "owner", "source", "current-policy", "installed-policy", "cancel"} {
		limit <- struct{}{}
		cases.Go(func() {
			defer func() { <-limit }()
			runCase(kind)
		})
	}
	cases.Wait()
}
