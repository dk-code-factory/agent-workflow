package workflows

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// These policy tests use a real completed executor/SQLite family and the existing
// deterministic command fixture. The actual Runner/captured nested graph is
// exercised independently in clirunner's terminal-history regression.
type historyPolicyEngine struct {
	*boundExecutionEngine
	changed                 bool
	currentCalls, histories int
	afterHistoricalMember   func()
}

func (e *historyPolicyEngine) NativePlanControls(ctx context.Context, c *NativePlanCapture, raw json.RawMessage) (NativePlanStructuralControls, json.RawMessage, runtimeexec.Policy, error) {
	e.currentCalls++
	if e.changed {
		return NativePlanStructuralControls{}, nil, runtimeexec.Policy{}, nativePlanInvalid()
	}
	return e.boundExecutionEngine.NativePlanControls(ctx, c, raw)
}
func (e *historyPolicyEngine) PrepareNativePlanVerification(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, _ string) (NativePlanVerifier, error) {
	if _, _, _, err := e.NativePlanControls(ctx, c, raw); err != nil {
		return nil, err
	}
	return e.boundExecutionEngine, nil
}
func (e *historyPolicyEngine) PrepareNativePlanHistory(context.Context, *NativePlanCapture, json.RawMessage, string) (NativePlanVerifier, error) {
	e.histories++
	return NativePlanVerifierFunc(func(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, r Run, s Snapshot) error {
		if err := e.boundExecutionEngine.VerifyNativePlan(ctx, c, raw, r, s); err != nil {
			return err
		}
		if e.afterHistoricalMember != nil {
			e.afterHistoricalMember()
		}
		return nil
	}), nil
}

func completedHistoryPolicyFixture(t *testing.T, changed bool) (*Executor, *SQLiteStore, *historyPolicyEngine, *boundCommandBoundary, *Run, RunRequest) {
	t.Helper()
	e, old, original, boundary, req := boundExecutionFixture(t)
	run, err := e.Run(t.Context(), req)
	if err != nil || run.Status != RunStatusSucceeded {
		t.Fatal(run, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenSQLite(old.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	engine := &historyPolicyEngine{boundExecutionEngine: original, changed: changed}
	next := &Executor{Store: store, Agents: engine, Boundary: boundary, Workers: &WorkerManager{}, WorkspaceDir: e.WorkspaceDir, MaxParallel: 4}
	if err := next.ConfigureNativePlanVerification(); err != nil {
		t.Fatal(err)
	}
	return next, store, engine, boundary, run, req
}

func TestNativeHistoryStorageMutationAlwaysCurrent(t *testing.T) {
	for _, operation := range []string{"claim", "resume", "automatic", "duplicate", "execution"} {
		t.Run(operation, func(t *testing.T) {
			e, store, engine, effects, root, _ := completedHistoryPolicyFixture(t, true)
			loaded, _, err := store.Load(t.Context(), root.ID)
			if err != nil || engine.histories == 0 {
				t.Fatal("genuine history was not read", err)
			}
			if operation == "duplicate" {
				if _, err := store.db.Exec("UPDATE executions SET request_id='prior-request' WHERE run_id=?", root.ID); err != nil {
					t.Fatal(err)
				}
			}
			beforeCurrent, beforeHistory := engine.currentCalls, engine.histories
			owner, calls := loaded.Owner, effects.calls
			var before []byte
			if err := store.db.QueryRow("SELECT record FROM runs WHERE id=?", root.ID).Scan(&before); err != nil {
				t.Fatal(err)
			}
			var changes int
			if err := store.db.QueryRow("SELECT total_changes()").Scan(&changes); err != nil {
				t.Fatal(err)
			}
			switch operation {
			case "claim":
				loaded.Status = RunStatusRunning
				err = store.Claim(t.Context(), loaded, RunStatusSucceeded)
			case "resume":
				_, err = store.QueueResume(t.Context(), root.ID, "new-request", false, 8)
			case "automatic":
				_, err = store.queueResume(t.Context(), root.ID, "", false, 8, true)
			case "duplicate":
				_, err = store.QueueResume(t.Context(), root.ID, "prior-request", false, 8)
			case "execution":
				err = e.VerifyNativePlan(t.Context(), root.ID)
			}
			if err == nil || engine.currentCalls <= beforeCurrent || engine.histories != beforeHistory || loaded.Owner != owner || effects.calls != calls {
				t.Fatal("mutation did not independently reject CURRENT before effects", operation, err)
			}
			var after []byte
			var afterChanges int
			if err := store.db.QueryRow("SELECT record FROM runs WHERE id=?", root.ID).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if err := store.db.QueryRow("SELECT total_changes()").Scan(&afterChanges); err != nil || afterChanges != changes || string(after) != string(before) {
				t.Fatal("rejected boundary changed owner/status/events/execution journal", err)
			}
		})
	}
}

func TestNativeHistoryCompatibleReadsAvoidFallback(t *testing.T) {
	_, store, engine, effects, root, req := completedHistoryPolicyFixture(t, false)
	if _, _, err := store.Load(t.Context(), root.ID); err != nil || engine.histories != 0 {
		t.Fatal("compatible read used historical recapture", err)
	}
	if _, err := store.QueueResume(t.Context(), root.ID, "compatible", false, 8); err != nil || engine.histories != 0 || effects.calls != 1 {
		t.Fatal("compatible succeeded resume changed behavior", err)
	}
	// A closed store makes even an attempted completion query fail. Preparing
	// the compatible verifier is pure and must still succeed without that scan.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	policy := store.nativePlanVerifier().(retainedReadPolicy)
	if _, err := policy.PrepareNativePlanVerification(t.Context(), req.NativePlan.Capture, req.NativePlan.Engine, root.ID); err != nil || engine.histories != 0 {
		t.Fatal("compatible preparation queried completion storage", err)
	}
}

func TestNativeHistoryFreshCompletionRecheckedAfterVerification(t *testing.T) {
	_, store, engine, _, root, _ := completedHistoryPolicyFixture(t, true)
	engine.afterHistoricalMember = func() {
		engine.afterHistoricalMember = nil
		if _, err := store.db.Exec("UPDATE runs SET status='running' WHERE id=?", root.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.Load(t.Context(), root.ID); err == nil || engine.histories != 1 {
		t.Fatal("historical verification reused stale terminal evidence", err)
	}
}

func TestNativeHistoryFreshAdmissionAndCompatibleClaim(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "compatible", true: "changed"}[changed], func(t *testing.T) {
			e, store, engine, effects, root, req := completedHistoryPolicyFixture(t, changed)
			if changed {
				if _, _, err := store.Load(t.Context(), root.ID); err != nil {
					t.Fatal(err)
				}
				histories := engine.histories
				if _, err := e.Prepare(t.Context(), req); err == nil || engine.histories != histories || effects.calls != 1 {
					t.Fatal("fresh admission borrowed historical authority", err)
				}
				return
			}
			loaded, _, err := store.Load(t.Context(), root.ID)
			if err != nil {
				t.Fatal(err)
			}
			owner := loaded.Owner
			loaded.Status = RunStatusRunning
			if err := store.Claim(t.Context(), loaded, RunStatusSucceeded); err != nil || loaded.Owner == owner || engine.histories != 0 {
				t.Fatal("compatible direct Claim changed behavior", err)
			}
		})
	}
}

func TestNativeHistoryCanonicalCompletionPredicate(t *testing.T) {
	mutations := map[string]func(*Run, *Snapshot){
		"unfinished-root": func(r *Run, _ *Snapshot) { r.FinishedAt = r.StartedAt.Add(-1) },
		"missing-job":     func(r *Run, _ *Snapshot) { delete(r.Jobs, "call") },
		"unknown-job":     func(r *Run, _ *Snapshot) { r.Jobs["extra"] = JobExecution{ID: "extra", Status: RunStatusSucceeded} },
		"missing-iteration": func(r *Run, _ *Snapshot) {
			j := r.Jobs["call"]
			j.Iterations = nil
			r.Jobs["call"] = j
		},
		"wrong-iteration-number": func(r *Run, _ *Snapshot) {
			j := r.Jobs["call"]
			j.Iterations[0].Number = 2
			r.Jobs["call"] = j
		},
		"inconsistent-iteration": func(r *Run, _ *Snapshot) {
			j := r.Jobs["call"]
			j.Iterations[0].Error = "not the final checkpoint"
			r.Jobs["call"] = j
		},
		"child/unfinished": func(r *Run, _ *Snapshot) { r.FinishedAt = r.StartedAt.Add(-1) },
		"child/missing-step": func(r *Run, _ *Snapshot) {
			j := r.Jobs["work"]
			delete(j.Steps, "command")
			j.Iterations[0].Steps = j.Steps
			r.Jobs["work"] = j
		},
		"child/unfinished-step": func(r *Run, _ *Snapshot) {
			j := r.Jobs["work"]
			s := j.Steps["command"]
			s.FinishedAt = s.StartedAt.Add(-1)
			j.Steps["command"] = s
			j.Iterations[0].Steps = j.Steps
			r.Jobs["work"] = j
		},
		"child/skipped-required-step": func(r *Run, _ *Snapshot) {
			j := r.Jobs["work"]
			j.Steps["command"] = StepExecution{ID: "command", Status: RunStatusSkipped}
			j.Iterations[0].Steps = j.Steps
			r.Jobs["work"] = j
		},
		"child/ordinary-edge-removed":    func(_ *Run, s *Snapshot) { s.ReusableInvocation = nil },
		"child/ordinary-edge-reparented": func(_ *Run, s *Snapshot) { s.ReusableInvocation.ParentRunID = "unrelated" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			_, store, _, effects, root, _ := completedHistoryPolicyFixture(t, true)
			stamp, eligible, err := store.completedNativeHistory(t.Context(), root.ID)
			if err != nil || !eligible || stamp == "" {
				t.Fatal("genuine ordinary completion is not eligible", err)
			}
			id := root.ID
			if len(name) > 6 && name[:6] == "child/" {
				id = reusableChildID(root.ID, "call", 1)
			}
			r, snapshot, _, err := store.loadNativePlanCheckpoint(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			mutate(r, &snapshot)
			record, err := marshalRunRecord(r)
			if err != nil {
				t.Fatal(err)
			}
			rawSnapshot, err := json.Marshal(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.Exec("UPDATE runs SET record=?,snapshot=? WHERE id=?", record, rawSnapshot, id); err != nil {
				t.Fatal(err)
			}
			if id != root.ID {
				parent, _, _, err := store.loadNativePlanCheckpoint(t.Context(), root.ID)
				if err != nil {
					t.Fatal(err)
				}
				call := parent.Jobs["call"]
				call.ChildJobs = r.Jobs
				call.Outputs = r.Outputs
				call.Iterations[0].Outputs = r.Outputs
				parent.Jobs["call"] = call
				parentRaw, err := marshalRunRecord(parent)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.Exec("UPDATE runs SET record=? WHERE id=?", parentRaw, root.ID); err != nil {
					t.Fatal(err)
				}
			}
			// The stimulus remains canonical; this exercises the new completion
			// proof rather than failing an unrelated raw JSON ordering check.
			if _, _, _, err := store.loadNativePlanCheckpoint(t.Context(), id); err != nil {
				t.Fatal("stimulus broke canonical decoding", err)
			}
			if _, eligible, err := store.completedNativeHistory(t.Context(), root.ID); err == nil && eligible {
				t.Fatal("incomplete canonical family qualified as completed history")
			}
			if effects.calls != 1 {
				t.Fatal("completion proof executed commands")
			}
		})
	}
}

func TestNativeHistoryUnsupportedDynamicsStayCurrent(t *testing.T) {
	for _, declaration := range []string{
		"for-each: {items: [{id: first}, {id: second}], key: '${{ item.id }}', concurrency: 1}",
		"for-each: {items: [{id: first}], key: '${{ item.id }}', concurrency: '${{ 1 }}'}",
	} {
		t.Run(declaration, func(t *testing.T) {
			root := "jobs:\n  call:\n    uses: workflows/child.yml\n    " + declaration + "\n"
			child := "on: {workflow_call: {}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}\n"
			e, store, _, _, req := envelopeBoundFixture(t, root, child)
			run, err := e.Run(t.Context(), req)
			if err != nil || run.Status != RunStatusSucceeded {
				t.Fatal("ordinary CURRENT execution changed", run, err)
			}
			if _, _, err := store.Load(t.Context(), run.ID); err != nil {
				t.Fatal("CURRENT read rejected unsupported historical shape", err)
			}
			if _, eligible, err := store.completedNativeHistory(t.Context(), run.ID); err == nil && eligible {
				t.Fatal("unsupported dynamic envelope selected historical authority")
			}
		})
	}
}

func orderedHistoryCorrectionFixture(t *testing.T, variant string) (*SQLiteStore, *Run) {
	t.Helper()
	root := "jobs:\n  call:\n    uses: workflows/child.yml\n    for-each: {items: [{id: one}], key: '${{ item.id }}', concurrency: 1}\n    with: {payload: '${{ item }}'}\n"
	child := "on: {workflow_call: {inputs: {payload: {type: object, required: true}}}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}\n"
	if variant == "empty-inputs" {
		root = "jobs:\n  call:\n    uses: workflows/child.yml\n    for-each: {items: [{id: one}], key: '${{ item.id }}', concurrency: 1}\n"
		child = "on: {workflow_call: {}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}\n"
	}
	if variant == "literal-item-data" {
		root = "jobs:\n  call:\n    uses: workflows/child.yml\n    for-each: {items: [{id: one, note: '${{ secrets.example }}'}], key: '${{ item.id }}', concurrency: 1}\n    with: {payload: '${{ item }}'}\n"
	}
	if variant == "forwarded-alias" {
		root = "on: {workflow_call: {secrets: {token: {required: true}}}}\njobs:\n  forward:\n    uses: workflows/child.yml\n    secrets: {local: '${{ secrets.token }}'}\n"
		child = "on: {workflow_call: {secrets: {local: {required: true}}}}\njobs:\n  call:\n    uses: workflows/leaf.yml\n    secrets: inherit\n    for-each: {items: [{id: one}], key: '${{ item.id }}', concurrency: 1}\n    with: {payload: '${{ item }}'}\n"
	}
	e, store, engine, effects, req := envelopeBoundFixture(t, root, child)
	if variant == "forwarded-alias" {
		recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
			record.Selection.Envelope.SecretRefs = map[string]string{"token": "FIXTURE_TOKEN_REFERENCE"}
			record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/leaf.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {payload: {type: object, required: true}}, secrets: {local: {required: true}}}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}\n")}})
		})
		req.Secrets = map[string]string{"token": "deterministic fixture credential"}
	}
	run, err := e.Run(t.Context(), req)
	if err != nil || run.Status != RunStatusSucceeded || effects.calls != 1 {
		t.Fatal("genuine ordered execution failed", run, err, effects.calls)
	}
	if _, _, err := store.Load(t.Context(), run.ID); err != nil {
		t.Fatal("CURRENT refused genuine completed family", err)
	}
	return store, run
}

func TestNativeHistorySupportedOrderedInputShapes(t *testing.T) {
	for _, variant := range []string{"empty-inputs", "forwarded-alias", "literal-item-data"} {
		t.Run(variant, func(t *testing.T) {
			store, run := orderedHistoryCorrectionFixture(t, variant)
			if err := nativePlanReadOnly(t, store, func() error {
				stamp, eligible, err := store.completedNativeHistory(t.Context(), run.ID)
				if err != nil || !eligible || stamp == "" {
					t.Fatalf("valid supported ordered history refused: %s, eligible=%v, error=%v", variant, eligible, err)
				}
				return nil
			}); err != nil {
				t.Fatal("historical eligibility changed storage", err)
			}
		})
	}
}

func TestNativeHistoryDanglingOrderedDefinitionRejectsWithoutPanic(t *testing.T) {
	store, run := orderedHistoryCorrectionFixture(t, "nonempty-inputs")
	_, snapshot, _, err := store.loadNativePlanCheckpoint(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	job := snapshot.Definitions[run.WorkflowRef].Jobs["call"]
	job.Uses = "workflows/absent.yml"
	snapshot.Definitions[run.WorkflowRef].Jobs["call"] = job
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.loadNativePlanCheckpoint(t.Context(), run.ID); err != nil {
		t.Fatal("dangling-source stimulus is not canonical", err)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Errorf("canonical dangling Uses panicked before strict engine comparison: %v", recovered)
		}
	}()
	if _, eligible, err := store.completedNativeHistory(t.Context(), run.ID); err == nil && eligible {
		t.Fatal("dangling ordered definition was accepted")
	}
}

func TestNativeHistoryOrderedCoordinateRefusals(t *testing.T) {
	for _, coordinate := range []string{
		"result-hash", "result-status", "result-jobs", "result-outputs", "physical-child-id",
		"child-ref", "child-inputs", "child-inputs-dropped", "child-ancestors", "child-logical-id",
		"parent-items", "parent-complete", "parent-outputs", "secret-dependent-key", "secret-dependent-items", "secret-dependent-with", "unknown-alias-root",
	} {
		t.Run(coordinate, func(t *testing.T) {
			store, root := orderedHistoryCorrectionFixture(t, "nonempty-inputs")
			if _, eligible, err := store.completedNativeHistory(t.Context(), root.ID); err != nil || !eligible {
				t.Fatal("pristine ordered history refused before mutation", err)
			}
			parent, parentSnap, _, err := store.loadNativePlanCheckpoint(t.Context(), root.ID)
			if err != nil {
				t.Fatal(err)
			}
			childID := iterationChildID(root.ID, "call", "one", 1)
			child, childSnap, _, err := store.loadNativePlanCheckpoint(t.Context(), childID)
			if err != nil {
				t.Fatal(err)
			}
			readItem := func(phase string) IterationItemResult {
				var raw []byte
				if err := store.db.QueryRow("SELECT record FROM iteration_attempts WHERE run_id=? AND job_id='call' AND phase=?", root.ID, phase).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				var item IterationItemResult
				if err := nativePlanStrictJSON(raw, &item); err != nil {
					t.Fatal(err)
				}
				return item
			}
			admitted, result := readItem("admitted"), readItem("result")
			job := parent.Jobs["call"]
			syncParent := false
			switch coordinate {
			case "result-hash":
				result.Fingerprint = "not-the-record-hash"
				syncParent = true
			case "result-status":
				result.Status = "pending"
				syncParent = true
			case "result-jobs":
				result.Jobs = map[string]JobExecution{}
				syncParent = true
			case "result-outputs":
				result.Outputs = map[string]any{"not-child-output": "changed"}
				syncParent = true
			case "physical-child-id":
				admitted.ChildID, result.ChildID = "unrelated-child", "unrelated-child"
				admitted.Fingerprint = iterationResultHash(admitted)
				syncParent = true
			case "child-ref":
				child.WorkflowRef = root.WorkflowRef // Existing local definition, wrong edge.
			case "child-inputs":
				childSnap.Inputs = map[string]any{"payload": map[string]any{"id": "not-one"}}
			case "child-inputs-dropped":
				childSnap.Inputs = nil
			case "child-ancestors":
				childSnap.Metadata["iteration_ancestors"] = []any{"not-the-owned-child"}
			case "child-logical-id":
				childSnap.Metadata["iteration_logical_run_id"] = "not-the-logical-coordinate"
			case "parent-items":
				job.Items[0].Status = "exhausted"
				job.Items[0].Fingerprint = iterationResultHash(job.Items[0])
			case "parent-complete":
				job.Complete = false
			case "secret-dependent-key", "secret-dependent-items", "secret-dependent-with":
				declaration := parentSnap.Definitions[root.WorkflowRef].Jobs["call"]
				switch coordinate {
				case "secret-dependent-key":
					declaration.ForEach.Key = "${{ secrets.token }}"
				case "secret-dependent-items":
					declaration.ForEach.Items = "${{ secrets.token }}"
				case "secret-dependent-with":
					declaration.With = map[string]any{"payload": map[string]any{"id": "${{ secrets.token }}"}}
				}
				parentSnap.Definitions[root.WorkflowRef].Jobs["call"] = declaration
			case "unknown-alias-root":
				parentSnap.CredentialAliases = map[string]string{"local": "unowned-root-name"}
			}
			if syncParent {
				// Keep the record hash and parent result projection coherent so a
				// jobs/outputs/status stimulus is not merely a stale hash or copy.
				if coordinate != "result-hash" {
					result.Fingerprint = iterationResultHash(result)
				}
				job.Items = []IterationItemResult{result}
			}
			items := iterationItemsValue(job.Items)
			for index, item := range items {
				if len(job.Items[index].Outputs) == 0 {
					item.(map[string]any)["outputs"] = map[string]any{}
				}
			}
			job.Outputs = map[string]any{"items": items, "complete": job.Complete}
			if coordinate == "parent-outputs" {
				job.Outputs["unexpected"] = true
			}
			parent.Jobs["call"] = job
			for _, member := range []struct {
				run  *Run
				snap Snapshot
			}{{parent, parentSnap}, {child, childSnap}} {
				record, err := marshalRunRecord(member.run)
				if err != nil {
					t.Fatal(err)
				}
				snapshot, err := json.Marshal(member.snap)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.Exec("UPDATE runs SET record=?,snapshot=? WHERE id=?", record, snapshot, member.run.ID); err != nil {
					t.Fatal(err)
				}
				if _, _, _, err := store.loadNativePlanCheckpoint(t.Context(), member.run.ID); err != nil {
					t.Fatal("ordered stimulus did not preserve canonical checkpoints", err)
				}
			}
			for phase, item := range map[string]IterationItemResult{"admitted": admitted, "result": result} {
				raw, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.Exec("UPDATE iteration_attempts SET record=? WHERE run_id=? AND job_id='call' AND phase=?", raw, root.ID, phase); err != nil {
					t.Fatal(err)
				}
			}
			if _, eligible, err := store.completedNativeHistory(t.Context(), root.ID); err == nil && eligible {
				t.Fatal("corrupted ordered coordinate accepted", coordinate)
			}
		})
	}
}
