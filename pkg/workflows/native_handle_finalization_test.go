package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const nativeHandleReadQuery = `{"operation":"get_current_native_handles_v1"}`
const nativeHandleFinalizeQuery = `{"operation":"finalize_current_native_handles_v1"}`

const nativeHandleRoot = `jobs:
  analysis:
    uses: workflows/outer.yml
  unrelated:
    steps:
    - id: other
      uses: agent/run
      with: {agent: reviewer.yaml, prompt: Independent, model: captured, turns: 3, input: {exact: 9007199254740993}}
  finalize:
    needs: [analysis]
    container: {files: [helpers/]}
    steps:
    - id: close
      argv: [python3, /actions/helpers/action.py]
      protocol: action-v1
      effect: external_mutation
      caller-deadline: original-context-v1
      native-handles: close-direct-needs-v1
      input-schema: {type: object}
      output-schema: {type: object}
      input: {}
`
const nativeHandleOuter = `on: {workflow_call: {}}
jobs:
  stages:
    uses: workflows/stage.yml
    repeat: {max-attempts: 3, until: '${{ iteration.number == 3 }}'}
`
const nativeHandleStage = `on: {workflow_call: {}}
jobs:
  native:
    steps:
    - id: first
      uses: agent/run
      with: {agent: reviewer.yaml, prompt: Inspect, model: captured, turns: 3, input: {exact: 9007199254740993}}
`

func nativeHandleFixture(t *testing.T, inspect func(context.Context, *taskStateService, ActionContext) error, stages ...string) (*Executor, *SQLiteStore, RunRequest) {
	return nativeHandleFixtureWithRoot(t, nativeHandleRoot, inspect, stages...)
}
func nativeHandleFixtureWithRoot(t *testing.T, root string, inspect func(context.Context, *taskStateService, ActionContext) error, stages ...string) (*Executor, *SQLiteStore, RunRequest) {
	t.Helper()
	e, store, engine, _, req := nativeDependencyFixture(t, root, inspect)
	stage, outer := nativeHandleStage, nativeHandleOuter
	if len(stages) >= 1 {
		stage = stages[0]
	}
	if len(stages) == 2 {
		outer = stages[1]
	}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/outer.yml", Mode: 0644, Data: []byte(outer)}}, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/stage.yml", Mode: 0644, Data: []byte(stage)}})
	})
	entries, paths := []AssetInput{}, []string{}
	for _, source := range req.NativePlan.Capture.sources {
		entries = append(entries, source.Input)
		paths = append(paths, source.Input.Path)
	}
	manifest, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	req.Package.Entries, req.Package.Binding.Digest = entries, manifest.ID
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: req.Package.Binding, Paths: paths}
	})
	if _, err := req.NativePlan.Capture.Inspect(t.Context(), req.Ref); err != nil {
		t.Fatal("captured finalizer graph", err)
	}
	controls, _, _, err := engine.NativePlanControls(t.Context(), req.NativePlan.Capture, req.NativePlan.Engine)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&Executor{}).loadCaptured(t.Context(), req.NativePlan.Capture, req.Ref, controls.Task, controls.Output); err != nil {
		t.Fatal("finalizer captured loader", err)
	}
	if _, _, err = req.NativePlan.Capture.executionProjection(t.Context(), req.Ref, randomID(), controls); err != nil {
		t.Fatal("finalizer execution projection", err)
	}
	e.nativePlan = req.NativePlan
	return e, store, req
}

func TestNativeHandleFinalizerOwnsAllRepeatedPhysicalSessionsAndContinuations(t *testing.T) {
	var checked bool
	e, store, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		// Continue each actual original native worker through the authenticated
		// controller API before closing it. No source-selected identity is supplied
		// by a helper; the original journal supplies every attempt and worker.
		current, err := s.store.currentHelperRun(ctx, &helperInvocation{helperCoordinate(ac), "execute"})
		if err != nil {
			return err
		}
		initial, err := s.store.auditNativeHandles(ctx, current, s.executor.nativePlan.Capture)
		if err != nil {
			return err
		}
		for _, handle := range initial.evidence.Handles {
			worker, err := s.executor.Workers.Get(ctx, current.RootRunID, handle.Agent)
			if err != nil {
				return err
			}
			msg, err := s.executor.Workers.sendTask(ctx, current.RootRunID, worker.ID, "fixture-controller-continuation", AgentRequest{InvocationID: handle.AttemptID, Prompt: "Continue original assessment", Input: map[string]any{"exact": json.Number("9007199254740993")}, Model: "captured", Definition: worker.Definition})
			if err != nil {
				return err
			}
			_, err = s.executor.Workers.WaitMessage(ctx, WorkerWaitRequest{RunID: current.RootRunID, OperationID: "fixture-continuation-" + worker.ID, WorkerID: worker.ID, MessageID: msg.ID, Deadline: msg.EnqueuedAt.Add(worker.TurnDuration)})
			if err != nil {
				return err
			}
		}
		invocation := &helperInvocation{helperCoordinate(ac), "execute"}
		before, err := s.nativeHandles(ctx, invocation, false)
		if err != nil {
			return err
		}
		if before.Finalized || len(before.Handles) != 3 {
			return fmt.Errorf("original repeated scope incomplete: %+v", before)
		}
		out, err := s.nativeHandles(ctx, invocation, true)
		if err != nil {
			return err
		}
		if !out.Finalized || out.ScopeDigest != before.ScopeDigest {
			return fmt.Errorf("finalization identity differs")
		}
		workers := map[string]bool{}
		messages := map[string]bool{}
		for _, handle := range out.Handles {
			if handle.Workflow != "workflows/stage.yml" || handle.Job != "native" || !handle.WorkerPresent || !handle.Closed || len(handle.Messages) != 2 {
				return fmt.Errorf("unrelated/incomplete handle: %+v", handle)
			}
			workers[handle.Agent] = true
			for _, message := range handle.Messages {
				if !message.Terminal || !message.CleanupConfirmed || message.Status != RunStatusSucceeded || len(message.SessionFingerprint) != 64 {
					return fmt.Errorf("unsettled message: %+v", message)
				}
				messages[message.MessageID] = true
			}
		}
		if len(workers) != 3 || len(messages) != 6 {
			return fmt.Errorf("historical sessions/messages lost")
		}
		for id := range workers {
			if err = s.executor.Workers.reopenAgentTask(ctx, out.CurrentRun.RootRunID, id, s.executor.nativeRole()); err == nil {
				return fmt.Errorf("finalized worker reopened")
			}
			if err = s.executor.Workers.Resume(ctx, out.CurrentRun.RootRunID, id); err == nil {
				return fmt.Errorf("finalized worker resumed")
			}
			if _, err = s.executor.Workers.sendTask(ctx, out.CurrentRun.RootRunID, id, "new-finalized-message", AgentRequest{Prompt: "forbidden"}); err == nil {
				return fmt.Errorf("finalized worker admitted new message")
			}
		}
		var scopedRun string
		for _, handle := range out.Handles {
			scopedRun = handle.RunID
			break
		}
		if _, _, err = s.store.Begin(ctx, scopedRun, "native", "new-native-step", 1, true); err == nil {
			return fmt.Errorf("closed subtree admitted a new physical attempt")
		}
		if _, err = s.executor.Workers.Spawn(ctx, WorkerSpec{RunID: out.CurrentRun.RootRunID, ParentID: out.Handles[0].Agent, Role: s.executor.nativeRole()}); err == nil {
			return fmt.Errorf("closed subtree spawned a new child worker")
		}
		all, err := s.executor.Workers.List(ctx, out.CurrentRun.RootRunID)
		if err != nil {
			return err
		}
		for _, worker := range all {
			if workers[worker.ID] {
				continue
			}
			if worker.Status == "closed" {
				return fmt.Errorf("unrelated root worker was closed")
			}
		}
		again, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "reconcile"}, true)
		if err != nil {
			return err
		}
		if !again.Finalized || again.ScopeDigest != out.ScopeDigest {
			return fmt.Errorf("idempotent reconciliation differs")
		}
		read, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "validate_checkpoint"}, false)
		if err != nil {
			return err
		}
		if !read.Finalized {
			return fmt.Errorf("read-only finalized receipt missing")
		}
		checked = true
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatalf("run=%+v checked=%v error=%v", run, checked, err)
	}
	var scopes, jobs, workers int
	if err = store.db.QueryRow("SELECT count(*) FROM native_handle_scopes").Scan(&scopes); err != nil {
		t.Fatal(err)
	}
	_ = store.db.QueryRow("SELECT count(*) FROM native_handle_jobs").Scan(&jobs)
	_ = store.db.QueryRow("SELECT count(*) FROM native_handle_workers").Scan(&workers)
	if scopes != 1 || jobs != 5 || workers != 3 {
		t.Fatal("wrong durable scope", scopes, jobs, workers)
	}
}

func TestNativeHandleQueriesEnforceOriginalDeclarationAndHookPhase(t *testing.T) {
	e, _, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
			d, revoke, err := s.capability(ctx, phase, ac)
			if err != nil {
				return err
			}
			code, raw := taskStateRPC(t, s, d.Token, nativeHandleReadQuery)
			var read HelperNativeHandlesEvidence
			if code != http.StatusOK || json.Unmarshal(raw, &read) != nil || read.Finalized || len(read.Handles) != 3 {
				return fmt.Errorf("readonly %s: %d %s", phase, code, raw)
			}
			if phase == "bindings" || phase == "validate_checkpoint" {
				if code, _ = taskStateRPC(t, s, d.Token, nativeHandleFinalizeQuery); code != http.StatusForbidden {
					return fmt.Errorf("readonly phase mutated handles: %d", code)
				}
			}
			for _, body := range []string{strings.Replace(nativeHandleReadQuery, "}", `,"run_id":"copied"}`, 1), strings.Replace(nativeHandleReadQuery, "}", `,"workers":[]}`, 1), strings.Replace(nativeHandleReadQuery, `"operation"`, `"Operation"`, 1), nativeHandleReadQuery + `{}`} {
				if code, _ = taskStateRPC(t, s, d.Token, body); code != http.StatusBadRequest {
					return fmt.Errorf("caller scope accepted: %d", code)
				}
			}
			revoke()
			if code, _ = taskStateRPC(t, s, d.Token, nativeHandleReadQuery); code != http.StatusUnauthorized {
				return fmt.Errorf("revoked capability accepted")
			}
		}
		copied := ac
		copied.AttemptID = "unowned-original-action"
		if out, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(copied), "execute"}, true); err == nil || out != nil {
			return fmt.Errorf("unowned original helper attempt acquired close authority")
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if run, err := e.Run(ctx, req); err != nil || run.Status != RunStatusSucceeded {
		t.Fatal(run, err)
	}
}

func TestNativeHandleFinalizerEnumeratesOrderedPhysicalChildren(t *testing.T) {
	checked := false
	outer := strings.Replace(nativeHandleOuter, "repeat: {max-attempts: 3, until: '${{ iteration.number == 3 }}'}", "for-each: {items: [{id: one}, {id: two}], key: item.id}", 1)
	e, _, req := nativeHandleFixture(t, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		out, err := s.nativeHandles(ctx, &helperInvocation{helperCoordinate(ac), "execute"}, true)
		if err != nil {
			return err
		}
		if !out.Finalized || len(out.Handles) != 2 || out.Handles[0].RunID == out.Handles[1].RunID {
			return fmt.Errorf("ordered original child enumeration differs")
		}
		checked = true
		return nil
	}, nativeHandleStage, outer)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if run, err := e.Run(ctx, req); err != nil || run.Status != RunStatusSucceeded || !checked {
		t.Fatal(run, checked, err)
	}
}
