package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHelperIdentityNewChildNeverWeakensHardFences(t *testing.T) {
	for _, injury := range []string{"unbounded", "foreign-origin", "foreign-source", "oversized-new-row", "stale-owner", "stale-generation", "finalizing", "external-cancel", "source-after-growth", "canceled", "expired"} {
		t.Run(injury, func(t *testing.T) {
			e, store, root, _, child, snap := workflowPublicChildFixture(t)
			root.Status = RunStatusRunning
			if err := store.Claim(t.Context(), root, RunStatusQueued); err != nil {
				t.Fatal(err)
			}
			base := fenceContext(t.Context(), root)
			ctx, cancel := context.WithTimeout(base, 5*time.Second)
			defer cancel()
			if injury == "unbounded" {
				ctx = base
			}
			if injury == "expired" {
				cancel()
				ctx, cancel = context.WithTimeout(base, 150*time.Millisecond)
				defer cancel()
			}
			service, err := e.newTaskStateService(ctx)
			if err != nil || service == nil {
				t.Fatal(service, err)
			}
			defer func() { _ = service.close() }()
			ac := ActionContext{RunID: root.ID, JobID: "call", StepID: "diagnostic-no-execution", AttemptID: "diagnostic-no-execution", Attempt: 1, Generation: root.Generation}
			d, revoke, err := service.capability(ctx, "validate_checkpoint", ac)
			if err != nil {
				t.Fatal(err)
			}
			defer revoke()
			v := &workflowClaimObservationBarrier{NativePlanVerifier: store.currentNativePlanVerifier(), ready: make(chan struct{}), joined: make(chan error, 1)}
			store.nativePlanMu.Lock()
			store.nativePlanEngine = v
			store.nativePlanMu.Unlock()
			joined := make(chan error, 1)
			var callsAtAdmission atomic.Int32
			go func() {
				select {
				case <-v.ready:
				case <-ctx.Done():
					v.joined <- ctx.Err()
					joined <- ctx.Err()
					return
				}
				err := store.Admit(ctx, child, snap)
				if err == nil {
					switch injury {
					case "foreign-origin":
						changed := *child
						changed.OriginID = "foreign-origin"
						var raw []byte
						raw, err = marshalRunRecord(&changed)
						if err == nil {
							_, err = store.db.ExecContext(ctx, "UPDATE runs SET record=? WHERE id=?", raw, child.ID)
						}
					case "foreign-source":
						var raw []byte
						var changed Snapshot
						raw, err = json.Marshal(snap)
						if err == nil {
							err = json.Unmarshal(raw, &changed)
						}
						if err == nil {
							changed.NativePlan.SHA256 = strings.Repeat("f", 64)
							raw, err = json.Marshal(changed)
						}
						if err == nil {
							_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=? WHERE id=?", raw, child.ID)
						}
					case "stale-owner":
						_, err = store.db.ExecContext(ctx, "UPDATE runs SET owner='foreign-owner' WHERE id=?", root.ID)
					case "stale-generation":
						_, err = store.db.ExecContext(ctx, "UPDATE runs SET generation=generation+1 WHERE id=?", root.ID)
					case "finalizing":
						_, err = store.db.ExecContext(ctx, "UPDATE executions SET finalizing=1 WHERE run_id=? AND generation=?", root.ID, root.Generation)
					case "external-cancel":
						_, err = store.db.ExecContext(ctx, "INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", root.ID)
					case "oversized-new-row":
						_, err = store.db.ExecContext(ctx, "UPDATE runs SET snapshot=zeroblob(?) WHERE id=?", maxNativePlanFamilyCheckpointBytes+1, child.ID)
					case "source-after-growth":
						var directory string
						directory, err = store.AssetBundlePath(snap.NativePlan.Source)
						if err == nil {
							name := filepath.Join(directory, "workflows/child.yml")
							err = os.Chmod(name, 0600)
							if err == nil {
								err = os.WriteFile(name, []byte("changed captured child source"), 0600)
							}
						}
					case "canceled":
						cancel()
					case "expired":
						<-ctx.Done()
					}
				}
				callsAtAdmission.Store(v.calls.Load())
				v.joined <- err
				joined <- err
			}()
			code, body := taskStateRPC(t, service, d.Token, `{"operation":"get_current_run"}`)
			if err := <-joined; err != nil {
				t.Fatal("controlled writer failed before the intended injury", err)
			}
			if code == http.StatusOK {
				t.Fatalf("%s exposed identity after growth: %d %s", injury, code, body)
			}
			if injury != "source-after-growth" && v.calls.Load() != callsAtAdmission.Load() {
				t.Fatal("hard injury restarted installed verifier", injury, callsAtAdmission.Load(), v.calls.Load())
			}
			if injury == "unbounded" {
				var refusal map[string]string
				if code != http.StatusConflict || json.Unmarshal(body, &refusal) != nil || refusal["error"] != errHelperFamilyExtended.Error() {
					t.Fatalf("unbounded read accepted or lost typed refusal: %d %s", code, body)
				}
			}
		})
	}
}

type identityGrowingVerifier struct {
	NativePlanVerifier
	root   string
	inside atomic.Bool
	grow   func(context.Context) error
}

func (v *identityGrowingVerifier) VerifyNativePlan(ctx context.Context, capture *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := v.NativePlanVerifier.VerifyNativePlan(ctx, capture, raw, run, snap); err != nil {
		return err
	}
	if run.ID == v.root && v.inside.CompareAndSwap(false, true) {
		defer v.inside.Store(false)
		return v.grow(ctx)
	}
	return nil
}

// The repeated child graph is authored before admission. Every new row uses
// real Admit and staged captured occurrences; no SQL row is fabricated here.
func TestHelperIdentityContinuousChildGrowthKeepsOriginalEnd(t *testing.T) {
	rootSource := "on: {workflow_call: {inputs: {count: {type: number, required: true}}}}\njobs:\n  call:\n    uses: workflows/child.yml\n    with: {count: '${{ inputs.count }}'}\n    repeat: {max-attempts: 100, until: '${{ false }}'}\n"
	e, store, engine, _, req := envelopeBoundFixture(t, rootSource, "")
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {count: {type: number, required: true}}}}\njobs: {work: {steps: [{id: forbidden, run: forbidden-live-command, shell: sh}]}}\n")}})
	})
	entries, paths := []AssetInput{}, []string{}
	for _, source := range req.NativePlan.Capture.Record().Sources {
		entries = append(entries, source.Input)
		paths = append(paths, source.Input.Path)
	}
	bundle, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	p := DispatchProvenance{Version: 1, RequestID: "continuous-child-original", Purpose: "workflow", RequestDigest: strings.Repeat("1", 64), WorkspaceDigest: strings.Repeat("2", 64), SourceDigest: strings.Repeat("3", 64), HostDigest: strings.Repeat("4", 64), Skill: "review"}
	binding := PackageBinding{Version: 1, Name: "child-fixture", PackageVersion: "1.0.0", EngineVersion: "1.0.0", Skill: "review", Workflow: req.Ref, Digest: bundle.ID, Dispatch: &p}
	req.Package = &PackageSource{Binding: binding, Entries: entries}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Inputs = map[string]any{"count": json.Number("9007199254740993")}
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: binding, Paths: paths}
		record.Selection.Envelope.RequestID = p.RequestID
	})
	root, err := e.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := store.Load(t.Context(), root.ID)
	if err != nil {
		t.Fatal(err)
	}
	root.Status = RunStatusRunning
	if err := store.Claim(t.Context(), root, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	e.nativePlan = req.NativePlan
	base := fenceContext(t.Context(), root)
	ctx, cancel := context.WithTimeout(base, 250*time.Millisecond)
	defer cancel()
	end, _ := ctx.Deadline()
	service, err := e.newTaskStateService(ctx)
	if err != nil || service == nil {
		t.Fatal(service, err)
	}
	defer func() { _ = service.close() }()
	ac := ActionContext{RunID: root.ID, JobID: "call", StepID: "diagnostic-no-execution", AttemptID: "diagnostic-no-execution", Attempt: 1, Generation: root.Generation}
	var admitted int
	v := &identityGrowingVerifier{NativePlanVerifier: store.currentNativePlanVerifier(), root: root.ID}
	v.grow = func(ctx context.Context) error {
		n := admitted + 1
		child := &Run{Version: 1, ID: reusableChildID(root.ID, "call", n), OriginID: root.ID, NativePlanSHA: root.NativePlanSHA, WorkflowRef: "workflows/child.yml", Status: RunStatusQueued, StartedAt: root.StartedAt, Jobs: map[string]JobExecution{}}
		childSnap := snap
		childSnap.RequestID = ""
		childSnap.NativePlan = nativePlanChildBinding(snap.NativePlan)
		childSnap.ReusableInvocation = &reusableInvocation{ParentRunID: root.ID, JobID: "call", Iteration: n}
		if err := e.stageNativePlanOccurrence(ctx, *child, &childSnap); err != nil {
			return err
		}
		if err := store.Admit(ctx, child, childSnap); err != nil {
			return err
		}
		admitted++
		return nil
	}
	store.nativePlanMu.Lock()
	store.nativePlanEngine = v
	store.nativePlanMu.Unlock()
	started := time.Now()
	got, err := service.readHelperIdentityCheckpoint(ctx, &helperInvocation{helperCoordinate(ac), "validate_checkpoint"}, "get_current_run")
	if got != nil || !errors.Is(err, context.DeadlineExceeded) || admitted < 2 || !time.Now().Before(end.Add(time.Second)) {
		t.Fatalf("continuous full-proof growth did not retain earlier original end: got=%v err=%v admitted=%d elapsed=%s", got, err, admitted, time.Since(started))
	}
	if actual, ok := ctx.Deadline(); !ok || actual != end {
		t.Fatal("growth changed original end")
	}
	t.Logf("actual admitted children=%d; complete reproof stopped at the same250ms original end; no child executed", admitted)
}
