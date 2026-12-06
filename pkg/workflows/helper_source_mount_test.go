package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// This source fixture has genuine admission, native capture, original helper
// journal and a current claimed owner. Its existing custom boundary is scripted;
// no container, guardian, capability association or runtime acceptance is claimed.
func jobSourceFixture(t *testing.T, nested bool) (*jobCapturedSource, *Executor, *SQLiteStore, context.Context, *NativePlanCapture) {
	t.Helper()
	service, store, root, ctx, ac, capture := sourceClosureEndpoint(t, nested)
	physical, snap, _, err := store.loadNativePlanCheckpoint(ctx, ac.RunID)
	if err != nil {
		t.Fatal(err)
	}
	job := snap.Definitions[physical.WorkflowRef].Jobs[ac.JobID]
	source, err := service.executor.newJobCapturedSource(ctx, RunRequest{runID: ac.RunID, Ref: physical.WorkflowRef, iteration: ac.Iteration, nativePlanBinding: snap.NativePlan}, ac.JobID, job)
	if err != nil || source == nil {
		t.Fatal(source, err)
	}
	t.Cleanup(func() { _ = source.close() })
	operation := runtimeexec.WithBinding(ctx, runtimeexec.Binding{Journal: store, Dir: store.Dir, RunID: root.ID, Owner: root.Owner, Generation: root.Generation, LogicalID: ac.AttemptID})
	return source, service.executor, store, operation, capture
}

func TestJobCapturedSourcePinsActualOriginalBeforeNewActionAdmission(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(map[bool]string{false: "root", true: "reusable-child"}[nested], func(t *testing.T) {
			p, e, store, ctx, capture := jobSourceFixture(t, nested)
			counts := func() []int {
				var out []int
				for _, table := range []string{"events", "action_attempts", "attempts", "invocations"} {
					var n int
					if err := store.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
						t.Fatal(err)
					}
					out = append(out, n)
				}
				return out
			}
			before := counts()
			read, err := p.prepare(ctx, e)
			if err != nil {
				t.Fatal("pin", err)
			}
			defer read.pin.handle.Close()
			if err = read.check(ctx); err != nil {
				t.Fatal("post-create boundary source fence", err)
			}
			manifest := capture.SourceManifest()
			if read.pin.coordinate != p.coordinate || read.pin.capture != capture.Identity() || read.pin.native == "" || read.pin.root != read.pin.source.OriginID || read.pin.source.Version != manifest.Version || read.pin.source.ID != manifest.ID || !reflect.DeepEqual(read.pin.source.Entries, manifest.Entries) {
				t.Fatal("original immutable source identity differs", read.pin)
			}
			if !reflect.DeepEqual(before, counts()) {
				t.Fatal("job-only pin fabricated an action/invocation or wrote a journal")
			}
			if p.pin != nil {
				t.Fatal("preparation installed an uncreated session pin")
			}
		})
	}
}

func TestJobCapturedSourceRejectsWrongCoordinateAndImplementation(t *testing.T) {
	for _, injury := range []string{"run", "workflow", "job", "iteration", "implementation", "runtime-owner", "runtime-generation", "runtime-directory", "missing-runtime-binding"} {
		t.Run(injury, func(t *testing.T) {
			p, e, _, ctx, _ := jobSourceFixture(t, false)
			switch injury {
			case "run":
				p.coordinate.run = randomID()
			case "workflow":
				p.coordinate.workflow = "workflows/foreign.yml"
			case "job":
				p.coordinate.job = "foreign"
			case "iteration":
				p.coordinate.iteration++
			case "implementation":
				var implementation ContainerImplementation
				if json.Unmarshal(p.implementation, &implementation) != nil {
					t.Fatal("fixture implementation")
				}
				implementation.Image.ID = "foreign-image"
				p.implementation, _ = json.Marshal(implementation)
			case "runtime-owner", "runtime-generation", "runtime-directory":
				b, _ := runtimeexec.BindingFrom(ctx)
				if injury == "runtime-owner" {
					b.Owner = "foreign"
				}
				if injury == "runtime-generation" {
					b.Generation++
				}
				if injury == "runtime-directory" {
					b.Dir = t.TempDir()
				}
				ctx = runtimeexec.WithBinding(ctx, b)
			case "missing-runtime-binding":
				ctx = runtimeexec.WithBinding(ctx, runtimeexec.Binding{})
			}
			read, err := p.prepare(ctx, e)
			if read != nil || err == nil {
				t.Fatal("foreign pin accepted", read, err)
			}
		})
	}
}

func TestJobCapturedSourceFinalFenceRejectsRealJournalInjuries(t *testing.T) {
	for _, injury := range []string{"owner", "generation", "checkpoint", "admission", "finalizing", "cancel", "family-member"} {
		t.Run(injury, func(t *testing.T) {
			p, e, store, ctx, _ := jobSourceFixture(t, false)
			read, err := p.prepare(ctx, e)
			if err != nil {
				t.Fatal(err)
			}
			defer read.pin.handle.Close()
			f := ctx.Value(fenceKey{}).(executionFence)
			var query string
			var args []any
			switch injury {
			case "owner":
				query, args = "UPDATE runs SET owner='foreign' WHERE id=?", []any{f.id}
			case "generation":
				query, args = "UPDATE runs SET generation=generation+1 WHERE id=?", []any{f.id}
			case "checkpoint":
				query, args = "UPDATE runs SET record=CAST(record AS TEXT)||' ' WHERE id=?", []any{f.id}
			case "admission":
				query, args = "DELETE FROM admission_requests WHERE request_id=?", []any{read.admission}
			case "finalizing":
				query, args = "UPDATE executions SET finalizing=1 WHERE run_id=? AND generation=?", []any{f.id, f.generation}
			case "cancel":
				query, args = "INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", []any{read.pin.root}
			case "family-member":
				query, args = "INSERT INTO runs(id,origin_id,status,record,snapshot,generation,owner,updated,admitted) SELECT ?,origin_id,status,record,snapshot,generation,owner,updated,admitted FROM runs WHERE id=?", []any{randomID(), f.id}
			}
			// Synchronize a real external SQL writer between the fresh proof
			// and the exact final pre-Start check; no fake verifier callback.
			written := make(chan error, 1)
			go func() { _, err := store.db.ExecContext(ctx, query, args...); written <- err }()
			if err = <-written; err != nil {
				t.Fatal("injury", err)
			}
			if err = read.check(ctx); err == nil {
				t.Fatal("changed original journal accepted", injury)
			}
		})
	}
}

func TestJobCapturedSourceIndependentReadRejectsActualChangedBytes(t *testing.T) {
	p, e, store, ctx, _ := jobSourceFixture(t, false)
	read, err := p.prepare(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	defer read.pin.handle.Close()
	directory, err := store.assetBundleDirectory(&read.pin.source)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(directory, "files", "originals", "closure.json")
	before, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(name, 0644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, []byte(`{"original":fals}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(name, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(name, before.Mode()); err != nil {
		t.Fatal(err)
	}
	if err = read.check(ctx); err == nil {
		t.Fatal("changed retained source bytes accepted")
	}
}

func TestJobCapturedSourceOwnerAndOperationContextsRemainIndependent(t *testing.T) {
	for _, injury := range []string{"old-operation-ended", "owner-canceled", "current-operation-canceled", "scope-close"} {
		t.Run(injury, func(t *testing.T) {
			p, e, _, ctx, _ := jobSourceFixture(t, false)
			operation, cancel := context.WithCancel(ctx)
			read, err := p.prepare(operation, e)
			if err != nil {
				t.Fatal(err)
			}
			defer read.pin.handle.Close()
			p.pin = read.pin // Only models the successful actual-create assignment.
			cancel()
			fresh := ctx
			switch injury {
			case "owner-canceled":
				p.cancel()
			case "current-operation-canceled":
				fresh = operation
			case "scope-close":
				scope := &jobContainerScope{source: p}
				if err = scope.close(ctx); err != nil {
					t.Fatal(err)
				}
			}
			err = read.check(fresh)
			if injury == "old-operation-ended" {
				if err != nil {
					t.Fatal("old hook replaced live job lifetime", err)
				}
			} else if !errors.Is(err, context.Canceled) {
				t.Fatal("canceled owner/current context accepted", err)
			}
		})
	}
}

func TestJobCapturedSourceLegacyAndNonnativeRemainUnchanged(t *testing.T) {
	e := &Executor{}
	for _, job := range []Job{{}, {Container: &JobContainer{}, Steps: []Step{{Run: "true"}}}, {Container: &JobContainer{}, Steps: []Step{{Protocol: ContainerActionV1}}}} {
		p, err := e.newJobCapturedSource(t.Context(), RunRequest{}, "job", job)
		if err != nil || p != nil {
			t.Fatal("nonnative source pin changed legacy route", p, err)
		}
	}
	p, err := e.newJobCapturedSource(t.Context(), RunRequest{nativePlanBinding: &NativePlanBinding{}}, "job", Job{Container: &JobContainer{}, Steps: []Step{{Run: "true"}}})
	if err != nil || p != nil {
		t.Fatal("legacy native container changed launch shape", p, err)
	}
}

func TestJobCapturedSourceStartRejectsChangedSelectedImplementation(t *testing.T) {
	p, e, _, ctx, _ := jobSourceFixture(t, false)
	var selected ContainerImplementation
	if err := json.Unmarshal(p.implementation, &selected); err != nil {
		t.Fatal(err)
	}
	selected.Image.ID = "changed-after-scope-construction"
	scope := &jobContainerScope{source: p, implementation: &selected, executor: e}
	if err := scope.start(ctx); err == nil || scope.session != nil || scope.taskState != nil {
		t.Fatal("changed implementation reached setup or physical launch", err)
	}
}

func TestJobCapturedSourcePreparationKeepsInstalledCurrentAndEnvelopePolicies(t *testing.T) {
	for _, injury := range []string{"engine", "boundary", "source-identity", "source-file", "helper-file", "canceled-opening"} {
		t.Run(injury, func(t *testing.T) {
			p, e, store, ctx, _ := jobSourceFixture(t, false)
			switch injury {
			case "engine":
				e.Agents.(*envelopeExecutionEngine).denied = true
			case "boundary":
				e.Boundary = nil // The original native plan binds its scripted boundary.
			case "source-identity", "source-file", "helper-file":
				_, snap, _, err := store.loadNativePlanCheckpoint(ctx, p.coordinate.run)
				if err != nil {
					t.Fatal(err)
				}
				if injury == "source-identity" {
					// A real row edit is not a caller-owned comparison identity.
					snap.NativePlan.Source.ID = digestBytes([]byte("foreign"))
					raw, err := json.Marshal(snap)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", raw, p.coordinate.run); err != nil {
						t.Fatal(err)
					}
				} else {
					var name string
					if injury == "source-file" {
						dir, err := store.assetBundleDirectory(snap.NativePlan.Source)
						if err != nil {
							t.Fatal(err)
						}
						name = filepath.Join(dir, "files", "originals", "closure.json")
					} else {
						bundle := snap.Definitions[p.coordinate.workflow].Jobs[p.coordinate.job].Container.Implementation.Bundle
						dir, err := store.HelperBundlePath(bundle)
						if err != nil {
							t.Fatal(err)
						}
						name = filepath.Join(dir, "helpers/action.py")
					}
					if err := os.Chmod(name, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(name, []byte("changed original"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "canceled-opening":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if injury == "helper-file" {
				// The unchanged launchOptions guard independently checks the
				// actual helper materialization BEFORE source preparation.
				var selected ContainerImplementation
				if err := json.Unmarshal(p.implementation, &selected); err != nil {
					t.Fatal(err)
				}
				if _, err := e.launchOptions(ctx, &selected, []string{"unused"}); err == nil {
					t.Fatal("changed mounted helper accepted by launch guard")
				}
				return
			}
			read, err := p.prepare(ctx, e)
			if read != nil || err == nil {
				t.Fatal("changed actual policy/source accepted", read, err)
			}
		})
	}
}

func TestJobCapturedSourceSeparatePhysicalOrderedChildren(t *testing.T) {
	rootSource := "jobs:\n  call:\n    uses: workflows/child.yml\n    for-each: {items: [one, two], key: '${{ item }}'}\n"
	childSource := `on: {workflow_call: {}}
jobs:
  accept:
    container: {files: [helpers/]}
    steps:
      - id: accept
        argv: [python3, /actions/helpers/action.py]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object}
        input: {}
`
	var actions []ActionContext
	e, store, engine, boundary, req := nativeDependencyFixture(t, rootSource, func(_ context.Context, _ *taskStateService, ac ActionContext) error {
		actions = append(actions, ac)
		return nil
	})
	e.Boundary = &sourceClosureBoundary{boundary}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte(childSource)}})
	})
	var entries []AssetInput
	var paths []string
	for _, source := range req.NativePlan.Capture.Record().Sources {
		entries, paths = append(entries, source.Input), append(paths, source.Input.Path)
	}
	manifest, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	req.Package.Entries, req.Package.Binding.Digest = entries, manifest.ID
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: req.Package.Binding, Paths: paths}
	})
	req.runID = randomID()
	e.bundleOrigin, e.nativePlan = req.runID, req.NativePlan
	root, err := e.Run(t.Context(), req)
	if err != nil || len(actions) != 2 || root.Status != RunStatusSucceeded {
		t.Fatal(root, err, actions)
	}
	root.Status = RunStatusInterrupted
	if err = store.Save(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	root, err = store.QueueResume(t.Context(), root.ID, "job-source-ordered-observation", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	root.Status = RunStatusRunning
	if err = store.Claim(t.Context(), root, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	ctx := fenceContext(t.Context(), root)
	ctx = runtimeexec.WithBinding(ctx, runtimeexec.Binding{Journal: store, Dir: store.Dir, RunID: root.ID, Owner: root.Owner, Generation: root.Generation})
	var pins []*jobSourcePin
	for _, ac := range actions {
		physical, snap, _, err := store.loadNativePlanCheckpoint(ctx, ac.RunID)
		if err != nil {
			t.Fatal(err)
		}
		p, err := e.newJobCapturedSource(ctx, RunRequest{runID: ac.RunID, Ref: physical.WorkflowRef, iteration: ac.Iteration, nativePlanBinding: snap.NativePlan}, ac.JobID, snap.Definitions[physical.WorkflowRef].Jobs[ac.JobID])
		if err != nil || p == nil {
			t.Fatal(p, err)
		}
		defer p.close()
		read, err := p.prepare(ctx, e)
		if err != nil {
			t.Fatal("ordered source pin", err)
		}
		defer read.pin.handle.Close()
		pins = append(pins, read.pin)
		if read.pin.coordinate.run != ac.RunID || read.pin.coordinate.iteration != ac.Iteration || ac.RunID == root.ID {
			t.Fatal("ordered physical child conflated with parent", read.pin.coordinate, ac)
		}
	}
	if pins[0].coordinate.run == pins[1].coordinate.run || pins[0].root != root.ID || pins[1].root != root.ID || pins[0].capture != pins[1].capture || pins[0].source.ID != pins[1].source.ID {
		t.Fatal("actual separate ordered admissions lost their shared original source identity")
	}
	// Reparent the real second ordered child after both proofs. The first
	// observation must also refuse this required family/journal injury.
	if _, err = store.db.Exec("UPDATE runs SET origin_id='foreign' WHERE id=?", actions[1].RunID); err != nil {
		t.Fatal(err)
	}
	for _, pin := range pins {
		if err = pin.handle.Check(ctx); err != nil {
			t.Fatal("local FD proof unexpectedly supplies family authority", err)
		}
	}
	// A new preparation independently authenticates the whole original family.
	physical, snap, _, err := store.loadNativePlanCheckpoint(ctx, actions[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.newJobCapturedSource(ctx, RunRequest{runID: physical.ID, Ref: physical.WorkflowRef, iteration: actions[0].Iteration, nativePlanBinding: snap.NativePlan}, actions[0].JobID, snap.Definitions[physical.WorkflowRef].Jobs[actions[0].JobID])
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	if read, err := p.prepare(ctx, e); read != nil || err == nil {
		t.Fatal("foreign required ordered child accepted", read, err)
	}
}

func TestJobCapturedSourceAdmittedIterationBoundsAndNoNativeDowngrade(t *testing.T) {
	for _, c := range []struct {
		job       Job
		iteration int
		valid     bool
	}{
		{Job{}, 0, false}, {Job{}, 1, true}, {Job{}, 2, false},
		{Job{Repeat: &Repeat{MaxAttempts: 2}}, 1, true},
		{Job{Repeat: &Repeat{MaxAttempts: 2}}, 2, true},
		{Job{Repeat: &Repeat{MaxAttempts: 2}}, 3, false},
	} {
		if jobSourceIterationFits(c.job, c.iteration) != c.valid {
			t.Fatal("source-declared repeat semantics changed", c)
		}
	}
	_, e, _, ctx, _ := jobSourceFixture(t, false)
	p, err := e.newJobCapturedSource(ctx, RunRequest{}, "job", Job{Container: &JobContainer{}, Steps: []Step{{Protocol: ContainerActionV1}}})
	if p != nil || err == nil {
		t.Fatal("eligible native job silently downgraded after lost binding", p, err)
	}
}

// This is a generic (non-dispatcher) native capture through the production
// executor, resident source decision and physical container API. The existing
// deterministic Docker fixture supplies no external container/runtime credit.
func TestJobCapturedSourceGenericNativeReachesPhysicalAPI(t *testing.T) {
	e, _, docker := containerExecutor(t)
	store := retainedAssetStore(t)
	e.Store = store
	e.MaxParallel, e.Slots, e.Workers = 4, make(chan struct{}, 4), &WorkerManager{}
	protocol := &protocolFixture{binding: "generic-original"}
	docker.helper = protocol.call
	capture, err := CaptureNativePlan(t.Context(), []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte(structuredWorkflow)}}}, NativePlanSelection{Classification: "nonsecret", Workspace: e.WorkspaceDir, Envelope: &NativePlanEnvelope{Version: 1}})
	if err != nil {
		t.Fatal(err)
	}
	engine := &envelopeExecutionEngine{boundExecutionEngine: boundExecutionEngine{source: capture.Identity()}}
	e.Agents = engine
	req := RunRequest{Ref: "workflows/main.yml", NativePlan: &NativePlanExecution{ExpectedIdentity: capture.Identity(), Entry: "workflows/main.yml", Capture: capture, Engine: json.RawMessage(`{"fixture":"actual-boundary"}`)}}
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || protocol.execute != 1 {
		t.Fatal("generic native structured execution", run, err, protocol.execute)
	}
	retained, err := store.ReadNativePlanExecution(t.Context(), run.ID, run.NativePlanSHA)
	if err != nil || retained == nil || retained.ExpectedIdentity != capture.Identity() {
		t.Fatal("actual native binding absent", retained, err)
	}
	e.nativePlan = retained // Run uses a private executor copy.
	if e.installedSourceMountRequired() {
		t.Fatal("generic capture acquired installed dispatch authority")
	}
	docker.mu.Lock()
	defer docker.mu.Unlock()
	if docker.creates == 0 || docker.executions == 0 {
		t.Fatal("resident physical API never reached", docker.creates, docker.executions)
	}
	for _, container := range docker.containers {
		select {
		case <-container.removed:
		default:
			t.Fatal("owned generic container not removed")
		}
	}
}

func TestJobCapturedSourceInstalledEligibilityCannotDowngrade(t *testing.T) {
	for _, injury := range []string{"missing-request-binding", "owned-package-only", "owned-package-missing-execution", "owned-package-missing-capture", "capture-only", "missing-source", "missing-admission", "foreign-capture"} {
		t.Run(injury, func(t *testing.T) {
			p, e, store, ctx, _ := jobSourceFixture(t, false)
			physical, snap, _, err := store.loadNativePlanCheckpoint(ctx, p.coordinate.run)
			if err != nil {
				t.Fatal(err)
			}
			job := snap.Definitions[physical.WorkflowRef].Jobs[p.coordinate.job]
			e.packageBinding = snap.Package // Restore the actual private Run projection for this inverse.
			req := RunRequest{runID: p.coordinate.run, Ref: physical.WorkflowRef, iteration: p.coordinate.iteration, nativePlanBinding: snap.NativePlan}
			switch injury {
			case "missing-request-binding":
				req.nativePlanBinding = nil
			case "owned-package-only":
				e.nativePlan = nil
				req.nativePlanBinding = nil
			case "owned-package-missing-execution":
				e.nativePlan = nil
			case "owned-package-missing-capture":
				copy := *e.nativePlan
				copy.Capture = nil
				e.nativePlan = &copy
			case "capture-only":
				e.packageBinding = nil
				req.nativePlanBinding = nil
			case "missing-source":
				directory, err := store.assetBundleDirectory(snap.NativePlan.Source)
				if err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(directory, "files", "workflows", "main.yml")
				if err = os.Chmod(filepath.Dir(name), 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.Remove(name); err != nil {
					t.Fatal(err)
				}
			case "missing-admission":
				if _, err = store.db.ExecContext(ctx, "DELETE FROM admission_requests"); err != nil {
					t.Fatal(err)
				}
			case "foreign-capture":
				_, _, _, _, foreign := boundExecutionFixture(t)
				e.nativePlan = foreign.NativePlan
				e.WorkspaceDir = foreign.NativePlan.Capture.selection.Workspace
			}
			if !e.installedSourceMountRequired() {
				t.Fatal("installed source requirement lost", injury)
			}
			pin, err := e.newJobCapturedSource(ctx, req, p.coordinate.job, job)
			if err == nil && pin != nil {
				defer pin.close()
				var read *jobSourceLaunchRead
				read, err = pin.prepare(ctx, e)
				if read != nil {
					defer read.pin.handle.Close()
				}
			}
			if injury == "foreign-capture" && err == nil {
				t.Fatal("foreign capture accepted")
			}
			if err == nil {
				t.Fatal("installed injury silently selected legacy or accepted", injury, pin)
			}
		})
	}
}
