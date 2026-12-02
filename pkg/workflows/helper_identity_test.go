package workflows

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func currentRunFixture(t *testing.T) (*taskStateService, *SQLiteStore, *Run, context.Context, ActionContext) {
	t.Helper()
	e, store, engine, _, req := envelopeBoundFixture(t, "on: {workflow_call: {inputs: {count: {type: number, required: true}}}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}", "")
	entries := []AssetInput{}
	paths := []string{}
	for _, source := range req.NativePlan.Capture.Record().Sources {
		entries = append(entries, source.Input)
		paths = append(paths, source.Input.Path)
	}
	bundle, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	p := DispatchProvenance{Version: 1, RequestID: "original-request", Purpose: "workflow", RequestDigest: strings.Repeat("1", 64), WorkspaceDigest: strings.Repeat("2", 64), SourceDigest: strings.Repeat("3", 64), HostDigest: strings.Repeat("4", 64), Skill: "review"}
	binding := PackageBinding{Version: 1, Name: "identity-fixture", PackageVersion: "1.0.0", EngineVersion: "1.0.0", Skill: "review", Workflow: req.Ref, Digest: bundle.ID, Dispatch: &p}
	req.Package = &PackageSource{Binding: binding, Entries: entries}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Inputs = map[string]any{"count": json.Number("9007199254740993")}
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: binding, Paths: paths}
		record.Selection.Envelope.RequestID = p.RequestID
	})
	run, err := e.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	run.Status = RunStatusRunning
	if err = store.Claim(t.Context(), run, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	ctx := fenceContext(t.Context(), run)
	service, err := e.newTaskStateService(ctx)
	if err != nil || service == nil {
		t.Fatal("native ungrouped endpoint", err)
	}
	t.Cleanup(func() {
		if err := service.close(); err != nil {
			t.Error(err)
		}
	})
	ac := ActionContext{RunID: run.ID, JobID: "work", StepID: "command", AttemptID: "original-attempt", Attempt: 1, Generation: run.Generation, CredentialRefs: "PRIVATE_REFERENCE", ExecutionFingerprint: "unrelated-action-domain"}
	return service, store, run, ctx, ac
}

func TestHelperCurrentRunCapabilityIdentityAndLostAcknowledgement(t *testing.T) {
	s, store, run, ctx, ac := currentRunFixture(t)
	var before int
	if err := store.db.QueryRow("SELECT count(*) FROM events").Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
		d, revoke, err := s.capability(ctx, phase, ac)
		if err != nil {
			t.Fatal(err)
		}
		if d.Group != "" {
			t.Fatal("identity created task group", d)
		}
		code, raw := taskStateRPC(t, s, d.Token, `{"operation":"get_current_run"}`)
		var got HelperCurrentRun
		wantAction := helperCoordinate(ac)
		wantAction.Workflow = run.WorkflowRef
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Version != 1 || got.RootRunID != run.ID || got.NativePlanIdentity != run.NativePlanSHA || got.RuntimeOwner.RunID != run.ID || got.OriginalAction != wantAction || got.Phase != phase || got.Provenance.RequestID != "original-request" {
			t.Fatalf("%s identity: %d %s", phase, code, raw)
		}
		// No start acknowledgement or consumer-provided root was needed. Original
		// typed admission lookup independently agrees with the capability response.
		admitted, err := store.DispatchRequest(t.Context(), "original-request")
		if err != nil || admitted.RunID != got.RootRunID || admitted.Package != got.Package || admitted.Provenance != got.Provenance {
			t.Fatal(admitted, err)
		}
		for _, private := range []string{"9007199254740993", "PRIVATE_REFERENCE", "unrelated-action-domain", `"token"`, `"secret_refs"`, `"inputs"`} {
			if strings.Contains(string(raw), private) {
				t.Fatal("identity leaked unrelated data", string(raw))
			}
		}
		for _, body := range []string{`{"operation":"get_current_run","run_id":"copied"}`, `{"operation":"get_current_run","group":"copied"}`, `{"operation":"get_current_run","context":{}}`, `{"operation":"get_current_run","task":"copied"}`, `{"operation":"get_current_run","task":""}`} {
			if code, _ := taskStateRPC(t, s, d.Token, body); code != http.StatusBadRequest {
				t.Fatal("caller identity selector accepted", code, body)
			}
		}
		if code, _ := taskStateRPC(t, s, d.Token, `{"operation":"get_claim","task":"historical","fingerprint":"old"}`); code == http.StatusOK {
			t.Fatal("identity-only channel gained group authority")
		}
		revoke()
		if code, _ := taskStateRPC(t, s, d.Token, `{"operation":"get_current_run"}`); code != http.StatusUnauthorized {
			t.Fatal("revoked identity accepted", code)
		}
	}
	var after, groups int
	if err := store.db.QueryRow("SELECT count(*) FROM events").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow("SELECT count(*) FROM task_groups").Scan(&groups); err != nil {
		t.Fatal(err)
	}
	if before != after || groups != 0 {
		t.Fatal("identity mutated state", before, after, groups)
	}
}

func TestHelperCurrentRunFreshVerificationAndOwnership(t *testing.T) {
	for _, change := range []string{"stale", "cancel", "finalizing", "inputs", "package", "assets", "admission", "foreign-action", "ordinary", "missing-action"} {
		t.Run(change, func(t *testing.T) {
			s, store, run, ctx, ac := currentRunFixture(t)
			if change == "foreign-action" || change == "ordinary" {
				foreign, _ := taskStateRun(t, store, "")
				ac.RunID = foreign.ID
			}
			var actions []ActionContext
			if change != "missing-action" {
				actions = []ActionContext{ac}
			}
			d, revoke, err := s.capability(ctx, "execute", actions...)
			if err != nil {
				t.Fatal(err)
			}
			defer revoke()
			switch change {
			case "stale":
				_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID)
			case "cancel":
				_, err = store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", run.ID)
			case "finalizing":
				_, err = store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", run.ID)
			case "inputs", "package":
				_, snap, loadErr := store.Load(t.Context(), run.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				if change == "inputs" {
					snap.Inputs["count"] = json.Number("9007199254740992")
				} else {
					snap.Package.Digest = strings.Repeat("f", 64)
				}
				raw, _ := json.Marshal(snap)
				_, err = store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID)
			case "assets":
				_, snap, loadErr := store.Load(t.Context(), run.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				root, pathErr := store.AssetBundlePath(snap.Package.Assets)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				err = os.Chmod(root, 0700)
				if err == nil {
					err = os.Chmod(root+"/workflows", 0700)
					if err == nil {
						err = os.Remove(root + "/workflows/reviewer.yaml")
					}
				}
			case "admission":
				_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", "original-request")
			}
			if err != nil {
				t.Fatal(err)
			}
			if code, raw := taskStateRPC(t, s, d.Token, `{"operation":"get_current_run"}`); code != http.StatusConflict {
				t.Fatalf("%s binding accepted: %d %s", change, code, raw)
			}
		})
	}
}

func TestHelperCurrentRunSameRootNewGenerationAndHistoricalClaims(t *testing.T) {
	s, store, run, ctx, ac := currentRunFixture(t)
	old, revokeOld, err := s.capability(ctx, "execute", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revokeOld()
	run.Status = RunStatusInterrupted
	if err := store.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.QueueResume(t.Context(), run.ID, "recovery", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Status = RunStatusRunning
	if err := store.Claim(t.Context(), resumed, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	current := fenceContext(t.Context(), resumed)
	d, revoke, err := s.capability(current, "reconcile", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	code, raw := taskStateRPC(t, s, d.Token, `{"operation":"get_current_run"}`)
	var got HelperCurrentRun
	if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.RootRunID != run.ID || got.OriginalAction.Generation != ac.Generation || got.RuntimeOwner.Generation <= ac.Generation {
		t.Fatalf("legitimate same-root recovery rejected: %d %s", code, raw)
	}
	if code, _ := taskStateRPC(t, s, old.Token, `{"operation":"get_current_run"}`); code != http.StatusConflict {
		t.Fatal("old generation remained active", code)
	}
	// An unrelated historical claim may coexist in a shared task group. It must
	// never become the current caller identity, nor change a completed receipt.
	historical, historicalCtx := taskStateRun(t, store, "historical-group")
	claim := TaskStateRequest{Operation: "claim", Task: "review", Fingerprint: "old-input", OperationID: "old-op"}
	taskStateCall(t, store, historicalCtx, claim)
	claim.Operation = "complete"
	claim.ResultReference = "receipt://completed"
	claim.EvidenceFingerprint = "old-evidence"
	taskStateCall(t, store, historicalCtx, claim)
	before := taskStateCall(t, store, historicalCtx, TaskStateRequest{Operation: "get_claim", Task: "review", Fingerprint: "old-input"})
	code, raw = taskStateRPC(t, s, d.Token, `{"operation":"get_current_run"}`)
	if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.RootRunID == historical.ID {
		t.Fatal("claim owner substituted for current root", code, string(raw))
	}
	after := taskStateCall(t, store, historicalCtx, TaskStateRequest{Operation: "get_claim", Task: "review", Fingerprint: "old-input"})
	a, _ := json.Marshal(before)
	b, _ := json.Marshal(after)
	if string(a) != string(b) {
		t.Fatal("identity altered historical receipt")
	}
}

func TestHelperCurrentRunDoesNotBroadenOrdinaryGroupCapabilities(t *testing.T) {
	service, store, run, ctx := taskStateEndpoint(t)
	descriptor, revoke, err := service.capability(ctx, "execute", ActionContext{RunID: run.ID, JobID: "ordinary", StepID: "ordinary"})
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	if code, _ := taskStateRPC(t, service, descriptor.Token, `{"operation":"get_current_run"}`); code != http.StatusConflict {
		t.Fatal("ordinary group invented native identity", code)
	}
	if code, _ := taskStateRPC(t, service, descriptor.Token, `{"operation":"reserve","name":"reviews","operation_id":"ordinary","limit":1,"amount":1}`); code != http.StatusOK {
		t.Fatal("ordinary grouped operation changed", code)
	}
	inspection, err := store.InspectTaskState(t.Context(), run.ID)
	if err != nil || len(inspection.Budgets) != 1 || inspection.Budgets[0].Used != 1 {
		t.Fatal(inspection, err)
	}
	raw, _ := json.Marshal(descriptor)
	if !strings.Contains(string(raw), `"group":"transport-tests"`) {
		t.Fatal("grouped descriptor changed", string(raw))
	}
}
