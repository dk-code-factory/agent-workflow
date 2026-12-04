package workflows

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Capture and persist an admitted root, but never execute its command or any
// native/helper boundary. The existing test engine verifies retained captures.
func workflowResultStore(t *testing.T, outputs string) (*SQLiteStore, *Run, DispatchProvenance) {
	t.Helper()
	workflow := "on: {workflow_call: {inputs: {count: {type: number, required: true}}, outputs: {" + outputs + "}}}\njobs: {work: {steps: [{id: forbidden, run: forbidden-live-command, shell: sh}]}}\n"
	e, store, engine, _, req := envelopeBoundFixture(t, workflow, "")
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
	provenance := DispatchProvenance{Version: 1, RequestID: "result-original", Purpose: "workflow", RequestDigest: strings.Repeat("1", 64), WorkspaceDigest: strings.Repeat("2", 64), SourceDigest: strings.Repeat("3", 64), HostDigest: strings.Repeat("4", 64), Skill: "review"}
	binding := PackageBinding{Version: 1, Name: "result-fixture", PackageVersion: "1.0.0", EngineVersion: "1.0.0", Skill: "review", Workflow: req.Ref, Digest: bundle.ID, Dispatch: &provenance}
	req.Package = &PackageSource{Binding: binding, Entries: entries}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Inputs = map[string]any{"count": json.Number("9007199254740993")}
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: binding, Paths: paths}
		record.Selection.Envelope.RequestID = provenance.RequestID
	})
	run, err := e.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return store, run, provenance
}

func saveWorkflowResult(t *testing.T, store *SQLiteStore, run *Run) {
	t.Helper()
	if err := store.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
}

func TestDispatchWorkflowResultPersistedDeclaredRedactedTruthAndReadOnlyReplay(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}, provisional: {value: '${{ true }}'}, nested: {value: '${{ secrets.token }}'}")
	run.Status = RunStatusSucceeded
	run.FinishedAt = time.Now().UTC()
	run.Outputs = map[string]any{"complete": false, "provisional": true, "nested": map[string]any{"credential-literal": []any{"prefix credential-literal", false, json.Number("9007199254740993")}}, "undeclared": "never-return"}
	redacted := redactedStore{Journal: store, secrets: map[string]string{"token": "credential-literal"}}
	if err := redacted.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	persisted, _ := json.Marshal(loaded.Outputs)
	if bytes.Contains(persisted, []byte("credential-literal")) {
		t.Fatal("persistence leaked credential")
	}
	var first []byte
	err = nativePlanReadOnly(t, store, func() error {
		for range 3 {
			result, err := store.DispatchWorkflowResult(t.Context(), run.ID, run.NativePlanSHA, p)
			if err != nil {
				return err
			}
			if !result.Ready || !result.Succeeded || !result.Terminal || result.Outputs["complete"] != false || result.Outputs["provisional"] != true || len(result.Outputs) != 3 {
				t.Fatal("application truth changed", result)
			}
			raw, _ := json.Marshal(result)
			if bytes.Contains(raw, []byte("credential-literal")) || bytes.Contains(raw, []byte("never-return")) || !bytes.Contains(raw, []byte("[REDACTED]")) || !bytes.Contains(raw, []byte("9007199254740993")) {
				t.Fatal("result redaction/type/selection differs", string(raw))
			}
			if first != nil && !bytes.Equal(first, raw) {
				t.Fatal("retained read changed")
			}
			first = raw
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := store.Attempts(t.Context(), run.ID)
	if err != nil || len(attempts) != 0 {
		t.Fatal("read executed work", attempts, err)
	}
}

func TestDispatchWorkflowResultRequiresSuccessfulFinalizedRootAndDeclaredValue(t *testing.T) {
	for _, status := range []string{RunStatusQueued, RunStatusRunning, RunStatusWaiting, RunStatusFailed, RunStatusCanceled, RunStatusSkipped, RunStatusNeedsAttention, RunStatusSucceeded} {
		t.Run(status, func(t *testing.T) {
			store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
			run.Status = status
			run.Outputs = map[string]any{"complete": false}
			saveWorkflowResult(t, store, run)
			result, err := store.DispatchWorkflowResult(t.Context(), run.ID, run.NativePlanSHA, p)
			if err != nil || result.Ready || result.Outputs != nil {
				t.Fatal("unfinalized/unsuccessful result exposed", result, err)
			}
		})
	}
	for _, declared := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-declaration", true: "missing-value"}[declared], func(t *testing.T) {
			outputs := ""
			if declared {
				outputs = "complete: {value: '${{ false }}'}"
			}
			store, run, p := workflowResultStore(t, outputs)
			run.Status = RunStatusSucceeded
			run.FinishedAt = time.Now().UTC()
			saveWorkflowResult(t, store, run)
			result, err := store.DispatchWorkflowResult(t.Context(), run.ID, run.NativePlanSHA, p)
			if declared {
				if err == nil || result != nil {
					t.Fatal("missing declared output accepted", result, err)
				}
			} else if err != nil || result.Ready || result.Outputs != nil {
				t.Fatal("absent result gained readiness", result, err)
			}
		})
	}
}

func TestDispatchWorkflowResultRejectsForeignBindingAndCaptureTampering(t *testing.T) {
	for _, fault := range []string{"purpose", "request", "skill", "plan", "child", "capture"} {
		t.Run(fault, func(t *testing.T) {
			store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
			run.Status = RunStatusSucceeded
			run.FinishedAt = time.Now().UTC()
			run.Outputs = map[string]any{"complete": false}
			saveWorkflowResult(t, store, run)
			expected := run.NativePlanSHA
			switch fault {
			case "purpose":
				p.Purpose = "configuration"
			case "request":
				p.RequestID = "foreign"
			case "skill":
				p.Skill = "foreign"
			case "plan":
				expected = strings.Repeat("0", 64)
			case "child":
				run.OriginID = strings.Repeat("a", 32)
				raw, err := marshalRunRecord(run)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = store.db.Exec("UPDATE runs SET record=? WHERE id=?", raw, run.ID); err != nil {
					t.Fatal(err)
				}
			case "capture":
				_, snap, err := store.Load(t.Context(), run.ID)
				if err != nil {
					t.Fatal(err)
				}
				snap.Definitions[run.WorkflowRef].On.WorkflowCall.Outputs["forged"] = Output{Value: "true"}
				raw, err := json.Marshal(snap)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID); err != nil {
					t.Fatal(err)
				}
			}
			if result, err := store.DispatchWorkflowResult(t.Context(), run.ID, expected, p); err == nil || result != nil {
				t.Fatal("foreign/tampered result accepted", result, err)
			}
		})
	}
}

func TestDispatchWorkflowResultOversizeFailsWithoutReturningValue(t *testing.T) {
	store, run, p := workflowResultStore(t, "complete: {value: '${{ false }}'}")
	run.Status = RunStatusSucceeded
	run.FinishedAt = time.Now().UTC()
	run.Outputs = map[string]any{"complete": strings.Repeat("<", (1<<20)/6)}
	saveWorkflowResult(t, store, run)
	result, err := store.DispatchWorkflowResult(t.Context(), run.ID, run.NativePlanSHA, p)
	if result != nil || err == nil || !strings.Contains(err.Error(), "oversized enclosing workflow result") {
		t.Fatal("oversize value escaped fail-closed read", result, err)
	}
}
