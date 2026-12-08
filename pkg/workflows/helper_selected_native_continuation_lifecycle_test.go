package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// These positive SCRIPTED fixtures include several durable workflow rounds.
// Allocate their race-test budget once, before admission; resume and every
// observation must retain this exact original end. Expiry injuries continue
// to use the separate original 15-second fixture.
func selectedContinuationPositiveEnd(t *testing.T, ctx context.Context) (context.Context, context.CancelFunc, *CallerDeadline) {
	t.Helper()
	tick, err := helperMonotonicNS()
	if err != nil {
		t.Fatal(err)
	}
	end, err := CaptureCallerDeadline(tick + int64(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	bounded, cancel, err := WithOriginalCallerDeadline(ctx, end)
	if err != nil {
		t.Fatal(err)
	}
	return bounded, cancel, end
}

type selectedContinuationCut struct {
	*selectedContinuationBoundary
	cut    bool
	before func(context.Context, ActionContext) error
}

func (b *selectedContinuationCut) RunContainerAction(ctx context.Context, req ContainerActionRequest) (ContainerActionResponse, error) {
	if req.Phase == "bindings" && req.Context.JobID == "prepare" {
		if !b.cut {
			b.cut = true
			return ContainerActionResponse{}, fmt.Errorf("fixture cut before original continuation")
		}
		if b.before != nil {
			before := b.before
			b.before = nil
			if err := before(ctx, req.Context); err != nil {
				return ContainerActionResponse{}, err
			}
		}
	}
	return b.selectedContinuationBoundary.RunContainerAction(ctx, req)
}

func TestSelectedNativeContinuationOriginalClosedResume(t *testing.T) {
	for _, profile := range []string{"codex-app-server@0.173.0/local-skill-no-delegation-v1", "claude-sdk@0.3.334/sonnet46-one-read-child-v1"} {
		t.Run(profile, func(t *testing.T) {
			observations := []*HelperSelectedNativeContinuationEvidence{}
			var original *Worker
			e, store, _, req := selectedContinuationFixture(t, profile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				out, err := selectedContinuationRPC(ctx, s, ac)
				if err != nil {
					return err
				}
				if len(observations) == 0 {
					actual, err := s.executor.Workers.Get(ctx, out.Continuation.CurrentRun.RootRunID, out.Continuation.Agent)
					if err != nil {
						return err
					}
					want := *original
					want.Status = "idle"
					if want.SessionOwnerID == "" {
						want.SessionOwnerID = want.ID
					}
					if actionHash(actual) != actionHash(want) {
						return fmt.Errorf("selected reopening changed session/skill/ledger/remaining")
					}
				}
				observations = append(observations, out)
				return nil
			})
			cut := &selectedContinuationCut{selectedContinuationBoundary: e.Boundary.(*selectedContinuationBoundary)}
			e.Boundary = cut
			ctx, cancel, end := selectedContinuationPositiveEnd(t, t.Context())
			defer cancel()
			req.callerDeadline = end
			run, err := e.Run(ctx, req)
			if err == nil || run == nil || !cut.cut || len(observations) != 0 {
				t.Fatal("missing original cut", run, err, observations)
			}
			workers, err := e.Workers.List(ctx, run.ID)
			if err != nil || len(workers) != 1 || workers[0].Status != "closed" || workers[0].Remaining != 4 {
				t.Fatal(workers, err)
			}
			w := workers[0]
			original = &w
			messages, err := e.Workers.Messages(ctx, run.ID, w.ID)
			if err != nil || len(messages) != 1 || messages[0].Status != RunStatusSucceeded {
				t.Fatal(messages, err)
			}
			originalMessage := actionHash(messages[0])
			resumed, err := e.Resume(ctx, run.ID, nil, true)
			if err != nil || resumed == nil || resumed.Status != RunStatusSucceeded || len(observations) != 6 {
				t.Fatal("same selected session resume", resumed, err, len(observations))
			}
			if observations[0].Continuation.Latest.Generation >= observations[0].Continuation.CurrentRun.RuntimeOwner.Generation {
				t.Fatal("selected preparation did not observe the original prior-generation message")
			}
			var reopened int
			if err = store.db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE run_id=? AND type='agent.session_reopened'", run.ID).Scan(&reopened); err != nil || reopened != 1 {
				t.Fatal("missing exact original selected reopen", reopened, err)
			}
			for _, out := range observations {
				if out.Continuation.Agent != w.ID || out.Continuation.SessionFingerprint != NativeTaskSessionFingerprint(w.SessionID) || out.Continuation.Original.InvocationID != messages[0].ID || out.Skill.Identity != actionHash(w.Skill) {
					t.Fatal("replaced selected session", out)
				}
			}
			finalMessages, err := e.Workers.Messages(ctx, run.ID, w.ID)
			if err != nil || len(finalMessages) != 4 || actionHash(finalMessages[0]) != originalMessage {
				t.Fatal("replayed original selected message", finalMessages, err)
			}
			finalWorkers, err := e.Workers.List(ctx, run.ID)
			if err != nil || len(finalWorkers) != 1 || finalWorkers[0].Remaining != 1 || finalWorkers[0].TaskTurns != 5 || finalWorkers[0].SessionID != w.SessionID || finalWorkers[0].Status != "closed" {
				t.Fatal("selected allowance changed", finalWorkers, err)
			}
			_, snap, err := store.Load(ctx, run.ID)
			if err != nil || snap.CallerDeadline == nil || *snap.CallerDeadline != *end {
				t.Fatal("selected end renewed", snap.CallerDeadline, err)
			}
		})
	}
}

func TestSelectedNativeContinuationAcceptedExhaustedIsObservationOnly(t *testing.T) {
	accepted := 0
	var agent, root string
	e, store, _, req := selectedContinuationFixture(t, "codex-app-server@0.173.0/local-skill-no-delegation-v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if ac.JobID == "accept" && accepted == 2 {
			worker, err := s.executor.Workers.Get(ctx, root, agent)
			if err != nil || worker.Remaining != 0 {
				return fmt.Errorf("missing exhausted original before accepted: %v", err)
			}
			worker.Status = "closed"
			if err = s.executor.Workers.saveWorker(ctx, worker); err != nil {
				return err
			}
		}
		out, err := selectedContinuationRPC(ctx, s, ac)
		if err != nil {
			return err
		}
		agent, root = out.Continuation.Agent, out.Continuation.CurrentRun.RootRunID
		if ac.JobID == "prepare" && out.Continuation.Worker.RemainingTurns < 1 {
			return fmt.Errorf("exhausted prepare accepted")
		}
		if ac.JobID == "accept" {
			accepted++
			if accepted == 3 && (out.Continuation.Worker.RemainingTurns != 0 || out.Continuation.Latest.Sequence != 4 || out.Continuation.Worker.Status != "closed") {
				return fmt.Errorf("final accepted observation altered allowance")
			}
		}
		return nil
	}, 4)
	ctx, cancel, end := selectedContinuationPositiveEnd(t, t.Context())
	defer cancel()
	req.callerDeadline = end
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || accepted != 3 {
		t.Fatal(run, err, accepted)
	}
	_, snapshot, err := store.Load(ctx, run.ID)
	if err != nil || snapshot.CallerDeadline == nil || *snapshot.CallerDeadline != *end {
		t.Fatal("exhausted selected end renewed", snapshot, err)
	}
	worker, err := e.Workers.Get(ctx, run.ID, agent)
	if err != nil || worker.Remaining != 0 || worker.Status != "closed" {
		t.Fatal(worker, err)
	}
	if _, err = e.Workers.Send(ctx, run.ID, agent, "forbidden-extra-turn", "Do not renew"); err == nil {
		t.Fatal("observation granted another turn")
	}
}

func TestSelectedNativeContinuationCumulativeLedgerAndDetachedOutput(t *testing.T) {
	checked := false
	e, _, _, req := selectedContinuationFixture(t, "codex-app-server@0.173.0/local-skill-no-delegation-v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		if checked {
			return nil
		}
		checked = true
		initial, err := selectedContinuationRPC(ctx, s, ac)
		if err != nil {
			return err
		}
		worker, err := s.executor.Workers.Get(ctx, initial.Continuation.CurrentRun.RootRunID, initial.Continuation.Agent)
		if err != nil || len(worker.SkillEvidence.Observations) != 1 {
			return fmt.Errorf("missing initial selected ledger: %v", err)
		}
		observation := worker.SkillEvidence.Observations[0]
		observation.Key, observation.TurnID = "later-session-consumption", "later-original-session-turn"
		if err = worker.SkillEvidence.Observe(worker.Skill, observation); err != nil {
			return err
		}
		if err = s.executor.Workers.saveWorker(ctx, worker); err != nil {
			return err
		}
		current, err := selectedContinuationRPC(ctx, s, ac)
		if err != nil {
			return err
		}
		if current.Evidence.Basis != "original-selected-session" || current.Evidence.ObservationCount != 2 || current.Evidence.LedgerSHA256 == initial.Evidence.LedgerSHA256 || current.Evidence.MessageID != initial.Evidence.MessageID || current.Skill != initial.Skill {
			return fmt.Errorf("current cumulative ledger misrepresented")
		}
		before, _ := json.Marshal(current)
		current.Evidence.Observations[0].Kind = "foreign"
		current.Evidence.ObservationKindCounts["consumption"] = 999
		current.Continuation.Messages[0].Sequence = 999
		fresh, err := selectedContinuationRPC(ctx, s, ac)
		if err != nil {
			return err
		}
		after, _ := json.Marshal(fresh)
		if string(before) != string(after) {
			return fmt.Errorf("published selected continuation aliases current source")
		}
		return nil
	})
	ctx, cancel, end := continuationOriginalEnd(t, t.Context())
	defer cancel()
	req.callerDeadline = end
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, err, checked)
	}
}

func TestSelectedNativeContinuationClosedResumeRefusesUnsafeOriginal(t *testing.T) {
	for _, injury := range []string{"exhausted", "uncertain", "session", "original-end", "pending-child", "pending-mailbox"} {
		t.Run(injury, func(t *testing.T) {
			observed := 0
			e, store, _, req := selectedContinuationFixture(t, "codex-app-server@0.173.0/local-skill-no-delegation-v1", func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				if _, err := selectedContinuationRPC(ctx, s, ac); err != nil {
					return err
				}
				observed++
				return nil
			})
			cut := &selectedContinuationCut{selectedContinuationBoundary: e.Boundary.(*selectedContinuationBoundary)}
			e.Boundary = cut
			ctx, cancel, end := continuationOriginalEnd(t, t.Context())
			defer cancel()
			req.callerDeadline = end
			run, err := e.Run(ctx, req)
			if err == nil || run == nil || !cut.cut || observed != 0 {
				t.Fatal("missing original cut", run, err, observed)
			}
			workers, err := e.Workers.List(ctx, run.ID)
			if err != nil || len(workers) != 1 || workers[0].Status != "closed" {
				t.Fatal(workers, err)
			}
			original := workers[0]
			messages, err := e.Workers.Messages(ctx, run.ID, original.ID)
			if err != nil || len(messages) != 1 {
				t.Fatal(messages, err)
			}
			injured := false
			cut.before = func(current context.Context, ac ActionContext) error {
				injured = true
				w := original
				switch injury {
				case "exhausted":
					w.Remaining = 0
				case "uncertain":
					w.SkillTurnUncertain = true
				case "session":
					w.SessionID = "foreign-original-session"
				case "original-end":
					_, snap, err := store.Load(current, run.ID)
					if err != nil {
						return err
					}
					changed := *snap.CallerDeadline
					changed.EndNS--
					snap.CallerDeadline = &changed
					raw, _ := json.Marshal(snap)
					_, err = store.db.ExecContext(current, "UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID)
					return err
				case "pending-child":
					_, err := store.db.ExecContext(current, "INSERT INTO tool_calls VALUES(?,?,?,?,?,?,?,?,?)", run.ID, ac.Generation, messages[0].ID, "pending-child", skillChildServer, "foreign-child", "fingerprint", "dispatched", []byte(`{}`))
					return err
				case "pending-mailbox":
					message := messages[0]
					message.ID = "pending-selected-continuation"
					message.RequestID = "pending-selected-request"
					message.Sequence++
					message.Status = RunStatusQueued
					raw, _ := json.Marshal(message)
					_, err := store.db.ExecContext(current, "INSERT INTO messages VALUES(?,?,?,?,?,?)", message.ID, message.WorkerID, message.RequestID, message.Sequence, message.Status, raw)
					return err
				}
				return e.Workers.saveWorker(current, w)
			}
			_, err = e.Resume(ctx, run.ID, nil, true)
			if err == nil || !injured || observed != 0 {
				t.Fatal("unsafe selected original reopened", injury, err, injured, observed)
			}
			var reopened int
			if err = store.db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE run_id=? AND type='agent.session_reopened'", run.ID).Scan(&reopened); err != nil || reopened != 0 {
				t.Fatal("unsafe reopen granted", reopened, err)
			}
			after, err := e.Workers.Messages(ctx, run.ID, original.ID)
			if err != nil || len(after) == 0 || actionHash(after[0]) != actionHash(messages[0]) {
				t.Fatal("original selected message replayed", after, err)
			}
		})
	}
}
