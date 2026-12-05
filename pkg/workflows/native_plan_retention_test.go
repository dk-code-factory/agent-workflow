package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/ownership"
)

// This test-only engine checks the exact source-derived admitted snapshots.
// It is not an actual-engine admission fixture or a production constructor.
type retainedPlanEngineProbe struct {
	identity  string
	engine    json.RawMessage
	snapshots map[string]string
	calls     []string
	deny      bool
}

func (p *retainedPlanEngineProbe) VerifyNativePlan(_ context.Context, capture *NativePlanCapture, engine json.RawMessage, run Run, snap Snapshot) error {
	p.calls = append(p.calls, run.ID)
	if p.deny || capture.Record().Identity != p.identity || !bytes.Equal(engine, p.engine) || p.snapshots[run.ID] != actionHash(snap) {
		return errors.New("ENGINE_PRIVATE_CANARY: actual source/snapshot changed")
	}
	engine[0] = '!' // The next descendant must receive a detached record.
	view := capture.Record()
	view.Sources[0].Input.Data[0] = '!'
	return nil
}

type retainedPlanFixture struct {
	store           *SQLiteStore
	root, child     *Run
	snap, childSnap Snapshot
	capture         *NativePlanCapture
	engine          *retainedPlanEngineProbe
}

type retainedPlanInputCase struct {
	rootSpec, childSpec, with string
	inputs                    map[string]any
}

func nativeRetentionFixture(t *testing.T) retainedPlanFixture {
	t.Helper()
	return nativeRetentionInputsFixture(t, retainedPlanInputCase{
		rootSpec: "required: true", childSpec: "required: true", with: "count: '${{ inputs.count }}'",
		inputs: map[string]any{"count": json.Number("9007199254740993")},
	})
}

func nativeRetentionInputsFixture(t *testing.T, input retainedPlanInputCase) retainedPlanFixture {
	t.Helper()
	s := retainedAssetStore(t)
	sources := capturedClosureFixture()
	workspace := t.TempDir()
	for i := range sources {
		if sources[i].Input.Path == "workflows/main.yml" {
			sources[i].Input.Data = []byte("on: {workflow_call: {inputs: {count: {type: number, " + input.rootSpec + "}}}}\njobs: {call: {uses: workflows/reuse.yml, with: {" + input.with + "}}}\n")
		}
		if sources[i].Input.Path == "workflows/reuse.yml" {
			sources[i].Input.Data = []byte(strings.Replace(string(sources[i].Input.Data), "workflow_call: {}", "workflow_call: {inputs: {count: {type: number, "+input.childSpec+"}}}", 1))
		}
		name := filepath.Join(workspace, sources[i].Input.Path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, sources[i].Input.Data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	selection := NativePlanSelection{Classification: "nonsecret", Workspace: workspace}
	if input.inputs != nil {
		selection.Inputs = cloneJSONValue(input.inputs).(map[string]any)
	}
	capture, err := CaptureNativePlan(t.Context(), sources, selection)
	if err != nil {
		t.Fatal(err)
	}
	probe := &captureAdmissionProbe{}
	all, err := (&Executor{Agents: probe}).loadCaptured(t.Context(), capture, "workflows/main.yml", probe.AdmitNativeTask, probe.AdmitNativeOutput)
	if err != nil {
		t.Fatal(err)
	}
	root := &Run{ID: randomID(), Version: 1, WorkflowRef: "workflows/main.yml", Status: RunStatusSucceeded, NativePlanSHA: strings.Repeat("a", 64)}
	engineRecord := json.RawMessage(`{"engine":"test-only","number":9007199254740993}`)
	binding, err := s.stageNativePlan(t.Context(), root.ID, root.NativePlanSHA, root.WorkflowRef, capture, engineRecord)
	if err != nil {
		t.Fatal(err)
	}
	req := RunRequest{Inputs: selection.Inputs, Metadata: map[string]any{"origin_run_id": root.ID}}
	snap, err := snapshotFor(all, req, json.RawMessage(`{"role":"captured"}`), 2)
	if err != nil {
		t.Fatal(err)
	}
	snap.Version, snap.NativePlan = nativePlanSnapshotVersion, binding
	if err := s.Admit(t.Context(), root, snap); err != nil {
		t.Fatal(err)
	}
	child := &Run{ID: reusableChildID(root.ID, "call", 1), Version: 1, WorkflowRef: "workflows/reuse.yml", Status: RunStatusSucceeded, NativePlanSHA: root.NativePlanSHA}
	// Match execute: defaults enter the expression context, while snapshotFor
	// receives the raw request and renderMap supplies the child's raw request.
	resolved, err := resolveInputs(all[root.WorkflowRef].On.WorkflowCall, input.inputs, nil)
	if err != nil {
		t.Fatal(err)
	}
	childInputs, err := renderMap(all[root.WorkflowRef].Jobs["call"].With, expressionContext{Inputs: resolved})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolveInputs(all[child.WorkflowRef].On.WorkflowCall, childInputs, nil); err != nil {
		t.Fatal(err)
	}
	childSnap, err := snapshotFor(all, RunRequest{Inputs: childInputs, Metadata: req.Metadata}, snap.Roles, snap.Parallel)
	if err != nil {
		t.Fatal(err)
	}
	childSnap.Version, childSnap.NativePlan = snap.Version, binding
	childSnap.ReusableInvocation = &reusableInvocation{ParentRunID: root.ID, JobID: "call", Iteration: 1}
	if err := s.Admit(t.Context(), child, childSnap); err != nil {
		t.Fatal(err)
	}
	engine := &retainedPlanEngineProbe{identity: capture.Record().Identity, engine: bytes.Clone(engineRecord), snapshots: map[string]string{root.ID: actionHash(snap), child.ID: actionHash(childSnap)}}
	// Only owned fixture originals are removed. Restoration must use retained
	// bytes even after both host originals and caller-owned views are changed.
	if err := os.RemoveAll(workspace); err != nil {
		t.Fatal(err)
	}
	for i := range sources {
		sources[i].Input.Data[0] = '!'
	}
	if selection.Inputs != nil {
		selection.Inputs["count"] = "changed"
	}
	engineRecord[0] = '!'
	return retainedPlanFixture{s, root, child, snap, childSnap, capture, engine}
}

func nativePlanReadOnly(t *testing.T, s *SQLiteStore, check func() error) error {
	t.Helper()
	var before, after int
	if err := s.db.QueryRow("SELECT total_changes()").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	err := check()
	if _, reset := s.db.Exec("PRAGMA query_only=OFF"); reset != nil {
		t.Fatal(reset)
	}
	if scan := s.db.QueryRow("SELECT total_changes()").Scan(&after); scan != nil || before != after {
		t.Fatal("validation wrote to journal", scan, before, after)
	}
	return err
}

func TestNativePlanRetentionUsesOwnedSourcesAndEveryDescendant(t *testing.T) {
	f := nativeRetentionFixture(t)
	for _, id := range []string{f.root.ID, f.child.ID} {
		f.engine.calls = nil
		if err := nativePlanReadOnly(t, f.store, func() error { return f.store.verifyNativePlan(t.Context(), id, f.engine) }); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(f.engine.calls, []string{f.root.ID, f.child.ID}) {
			t.Fatal("missing descendant verification", f.engine.calls)
		}
	}
	restored, record, err := f.store.restoreNativePlan(t.Context(), f.snap.NativePlan)
	if err != nil || restored.Record().Identity != f.capture.Record().Identity || record.Selection.Inputs["count"] != json.Number("9007199254740993") {
		t.Fatal("capture/number changed", record, err)
	}
	if _, _, err := f.store.Load(t.Context(), f.root.ID); err == nil || err.Error() != "native_plan_execution_disabled" {
		t.Fatal("ordinary Load enabled bound recovery", err)
	}
	var refs int
	if err := f.store.db.QueryRow("SELECT count(*) FROM run_helper_assets WHERE run_id IN (?,?)", f.root.ID, f.child.ID).Scan(&refs); err != nil || refs != 4 {
		t.Fatal("source/record references missing", refs, err)
	}
}

// Defaults are execution context, not an added supplied-input identity. These
// snapshots are built by the same snapshotFor/renderMap path used by execute.
func TestNativePlanRetentionSuppliedInputsPreserveDefaults(t *testing.T) {
	for _, tc := range []struct {
		name        string
		input       retainedPlanInputCase
		root, child map[string]any
	}{
		{"root-default", retainedPlanInputCase{rootSpec: "default: 7", childSpec: "required: true", with: "count: 5"}, nil, map[string]any{"count": json.Number("5")}},
		{"child-default", retainedPlanInputCase{rootSpec: "required: true", childSpec: "default: 11", inputs: map[string]any{"count": json.Number("9")}}, map[string]any{"count": json.Number("9")}, nil},
		{"parent-default-forwarded", retainedPlanInputCase{rootSpec: "default: 7", childSpec: "required: true", with: "count: '${{ inputs.count }}'"}, nil, map[string]any{"count": json.Number("7")}},
		{"explicit-default", retainedPlanInputCase{rootSpec: "default: 7", childSpec: "default: 11", with: "count: '${{ inputs.count }}'", inputs: map[string]any{"count": json.Number("7")}}, map[string]any{"count": json.Number("7")}, map[string]any{"count": json.Number("7")}},
		{"precise-number", retainedPlanInputCase{rootSpec: "required: true", childSpec: "required: true", with: "count: '${{ inputs.count }}'", inputs: map[string]any{"count": json.Number("9007199254740993")}}, map[string]any{"count": json.Number("9007199254740993")}, map[string]any{"count": json.Number("9007199254740993")}},
		{"empty-supplied-map", retainedPlanInputCase{rootSpec: "default: 7", childSpec: "default: 11", inputs: map[string]any{}}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := nativeRetentionInputsFixture(t, tc.input)
			for _, checkpoint := range []struct {
				id     string
				inputs map[string]any
			}{{f.root.ID, tc.root}, {f.child.ID, tc.child}} {
				_, snap, _, err := f.store.loadNativePlanCheckpoint(t.Context(), checkpoint.id)
				if err != nil || !JSONValuesEqual(snap.Inputs, checkpoint.inputs) {
					t.Fatal("snapshot changed supplied/default input distinction", snap.Inputs, checkpoint.inputs, err)
				}
				f.engine.calls = nil
				if err := nativePlanReadOnly(t, f.store, func() error { return f.store.verifyNativePlan(t.Context(), checkpoint.id, f.engine) }); err != nil {
					t.Fatal("ordinary supplied input snapshot refused", err)
				}
				if !reflect.DeepEqual(f.engine.calls, []string{f.root.ID, f.child.ID}) {
					t.Fatal("default snapshot bypassed descendant verification", f.engine.calls)
				}
			}
		})
	}
}

func TestNativePlanRetentionRejectsRawAndCoherentInputMutations(t *testing.T) {
	for _, variant := range []string{"root-default-inserted", "explicit-default-dropped", "child-default-inserted", "forwarded-default-changed", "coherent-parent-child", "precise-number-rounded", "number-string", "unknown-raw-input"} {
		t.Run(variant, func(t *testing.T) {
			input := retainedPlanInputCase{rootSpec: "default: 7", childSpec: "default: 11", with: "count: '${{ inputs.count }}'"}
			if variant == "explicit-default-dropped" {
				input.inputs = map[string]any{"count": json.Number("7")}
			}
			if variant == "child-default-inserted" {
				input.with = ""
			}
			if variant == "precise-number-rounded" || variant == "number-string" {
				input.inputs = map[string]any{"count": json.Number("9007199254740993")}
			}
			f := nativeRetentionInputsFixture(t, input)
			changed := []string{f.root.ID}
			if variant == "child-default-inserted" || variant == "forwarded-default-changed" {
				changed = []string{f.child.ID}
			}
			if variant == "coherent-parent-child" || variant == "precise-number-rounded" || variant == "number-string" {
				changed = []string{f.root.ID, f.child.ID}
			}
			for _, id := range changed {
				rewriteNativeCheckpoint(t, f, id, func(_ *Run, snap *Snapshot) {
					switch variant {
					case "explicit-default-dropped":
						snap.Inputs = nil
					case "child-default-inserted":
						snap.Inputs = map[string]any{"count": json.Number("11")}
					case "precise-number-rounded":
						snap.Inputs = map[string]any{"count": json.Number("9007199254740992")}
					case "number-string":
						snap.Inputs = map[string]any{"count": "9007199254740993"}
					case "unknown-raw-input":
						snap.Inputs = map[string]any{"foreign": true}
					default:
						value := "8"
						if variant == "root-default-inserted" {
							value = "7"
						}
						snap.Inputs = map[string]any{"count": json.Number(value)}
					}
					// Deliberately approve this changed snapshot in the engine probe:
					// the workflow source/input check itself must reject it.
					f.engine.snapshots[id] = actionHash(*snap)
				})
			}
			for _, entry := range []string{f.root.ID, f.child.ID} {
				if err := nativePlanReadOnly(t, f.store, func() error { return f.store.verifyNativePlan(t.Context(), entry, f.engine) }); err == nil || err.Error() != "invalid_retained_native_plan" {
					t.Fatal("changed raw inputs accepted or diagnostics leaked", err)
				}
			}
		})
	}
}

func rewriteNativeCheckpoint(t *testing.T, f retainedPlanFixture, id string, change func(*Run, *Snapshot)) {
	t.Helper()
	r, snap, _, err := f.store.loadNativePlanCheckpoint(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	change(r, &snap)
	b, err := marshalRunRecord(r)
	if err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec("UPDATE runs SET record=?,snapshot=? WHERE id=?", b, p, id); err != nil {
		t.Fatal(err)
	}
}

func TestNativePlanRetentionRejectsIndependentMarkersAndActualSnapshotChanges(t *testing.T) {
	for _, variant := range []string{"run-marker", "snapshot-marker", "version", "child-run-marker", "child-snapshot-marker", "child-version", "binding-version", "record-missing", "source-missing", "foreign-source", "foreign-record", "role", "definition-and-hash", "input", "skill-input", "execution", "parent", "job", "iteration", "child-workflow", "cycle", "engine-denial", "engine-missing", "child-both-markers"} {
		t.Run(variant, func(t *testing.T) {
			f := nativeRetentionFixture(t)
			id := f.child.ID
			if variant == "run-marker" || variant == "snapshot-marker" || variant == "version" {
				id = f.root.ID
			}
			rewriteNativeCheckpoint(t, f, id, func(r *Run, s *Snapshot) {
				switch variant {
				case "run-marker", "child-run-marker":
					r.NativePlanSHA = ""
				case "snapshot-marker", "child-snapshot-marker":
					s.NativePlan = nil
				case "version", "child-version":
					s.Version = 1
				case "binding-version":
					s.NativePlan.Version++
				case "record-missing":
					s.NativePlan.Record = nil
				case "source-missing":
					s.NativePlan.Source = nil
				case "foreign-source":
					s.NativePlan.Source.OriginID = randomID()
				case "foreign-record":
					s.NativePlan.Record.OriginID = randomID()
				case "role":
					s.Roles = json.RawMessage(`{"role":"different"}`)
				case "definition-and-hash":
					w := s.Definitions["workflows/reuse.yml"]
					job := w.Jobs["review"]
					job.Steps[0].Definitions["b"].Model = "unauthorized"
					w.Jobs["review"] = job
					s.Hashes["workflows/reuse.yml"] = actionHash(w)
				case "input":
					s.Inputs["count"] = json.Number("9007199254740992")
				case "skill-input":
					s.SkillInputs = map[string]string{"selected": "foreign"}
				case "execution":
					s.Execution.Mode = "container"
				case "parent":
					s.ReusableInvocation.ParentRunID = randomID()
				case "job":
					s.ReusableInvocation.JobID = "absent"
				case "iteration":
					s.ReusableInvocation.Iteration = 0
				case "child-workflow":
					r.WorkflowRef = "workflows/main.yml"
				case "cycle":
					s.ReusableInvocation.ParentRunID = r.ID
				case "child-both-markers":
					r.NativePlanSHA, s.NativePlan, s.Version = "", nil, 1
				}
			})
			var engine NativePlanVerifier = f.engine
			if variant == "engine-denial" {
				f.engine.deny = true
			}
			if variant == "engine-missing" {
				engine = nil
			}
			for _, entry := range []string{f.root.ID, f.child.ID} {
				err := nativePlanReadOnly(t, f.store, func() error { return f.store.verifyNativePlan(t.Context(), entry, engine) })
				if err == nil || strings.Contains(err.Error(), "CANARY") {
					t.Fatal("changed retained execution accepted or leaked", err)
				}
			}
		})
	}
}

func TestNativePlanRetentionRejectsMissingReferencesAndCorruptedOwnedAssets(t *testing.T) {
	for _, variant := range []string{"root-source-ref", "root-record-ref", "child-source-ref", "child-record-ref", "registered-manifest", "source-bytes", "record-bytes", "source-owner", "source-manifest", "source-symlink", "source-absent"} {
		t.Run(variant, func(t *testing.T) {
			f := nativeRetentionFixture(t)
			bundle := f.snap.NativePlan.Source
			if strings.Contains(variant, "record") {
				bundle = f.snap.NativePlan.Record
			}
			if strings.HasSuffix(variant, "-ref") {
				id := f.root.ID
				if strings.HasPrefix(variant, "child") {
					id = f.child.ID
				}
				if _, err := f.store.db.Exec("DELETE FROM run_helper_assets WHERE run_id=? AND asset_id=?", id, bundle.ID); err != nil {
					t.Fatal(err)
				}
			} else if variant == "registered-manifest" {
				// Normal writes must not alter registered immutable assets. Only
				// this disposable fixture removes the guard to model corruption
				// underneath the write boundary, then tests read-only rejection.
				if _, err := f.store.db.Exec("UPDATE helper_assets SET manifest='{}' WHERE id=?", bundle.ID); err == nil {
					t.Fatal("registered manifest lost its immutable write guard")
				}
				if _, err := f.store.db.Exec("DROP TRIGGER helper_assets_immutable"); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.db.Exec("UPDATE helper_assets SET manifest='{}' WHERE id=?", bundle.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				directory, err := f.store.assetBundleDirectory(bundle)
				if err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(directory, "files", filepath.FromSlash(bundle.Entries[0].Path))
				if variant == "source-owner" {
					name = filepath.Join(directory, "owner.json")
				}
				if variant == "source-manifest" {
					name = filepath.Join(directory, "bundle.json")
				}
				if variant == "source-symlink" || variant == "source-absent" {
					if err := os.Chmod(filepath.Dir(name), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(name); err != nil {
						t.Fatal(err)
					}
					if variant == "source-symlink" {
						outside := filepath.Join(t.TempDir(), "sentinel")
						data, ok := f.capture.ReadFile(bundle.Entries[0].Path)
						if !ok {
							t.Fatal("missing source sentinel")
						}
						if err := os.WriteFile(outside, data, materializedAssetMode(bundle.Entries[0])); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() {
							actual, err := os.ReadFile(outside)
							if err != nil || !bytes.Equal(actual, data) {
								t.Error("external sentinel changed", err)
							}
						})
						if err := os.Symlink(outside, name); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Chmod(filepath.Dir(name), 0555); err != nil {
						t.Fatal(err)
					}
				} else {
					before, err := os.Lstat(name)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(name, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(name, []byte("CORRUPTION_CANARY"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(name, before.Mode().Perm()); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := nativePlanReadOnly(t, f.store, func() error { return f.store.verifyNativePlan(t.Context(), f.root.ID, f.engine) }); err == nil || strings.Contains(err.Error(), "CANARY") {
				t.Fatal("asset/ref corruption accepted or leaked", err)
			}
			if len(f.engine.calls) != 0 {
				t.Fatal("invalid retained assets reached engine", f.engine.calls)
			}
		})
	}
}

func TestNativePlanRetentionStrictCanonicalRecord(t *testing.T) {
	for _, variant := range []string{"duplicate", "nested-duplicate", "unknown", "trailing", "malformed", "version", "identity", "selection", "secret-engine", "oversize", "noncanonical"} {
		t.Run(variant, func(t *testing.T) {
			f := nativeRetentionFixture(t)
			_, record, err := f.store.restoreNativePlan(t.Context(), f.snap.NativePlan)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "duplicate":
				raw = append([]byte(`{"version":1,`), raw[1:]...)
			case "nested-duplicate":
				raw = bytes.Replace(raw, []byte(`"engine":{`), []byte(`"engine":{"engine":"duplicate",`), 1)
			case "unknown":
				raw = append([]byte(`{"unknown":true,`), raw[1:]...)
			case "trailing":
				raw = append(raw, []byte(` {}`)...)
			case "malformed":
				raw = []byte(`{"version":`)
			case "version":
				record.Version++
				raw, err = json.Marshal(record)
			case "identity":
				record.Identity = strings.Repeat("b", 64)
				raw, err = json.Marshal(record)
			case "selection":
				record.Selection.Inputs["count"] = 3
				raw, err = json.Marshal(record)
			case "secret-engine":
				record.Engine = json.RawMessage(`{"credential":"ghp_123456789012345678901234567890"}`)
				raw, err = json.Marshal(record)
			case "oversize":
				raw = []byte(strings.Repeat("x", maxNativePlanRecordBytes+1))
			case "noncanonical":
				raw = append([]byte(" \n"), raw...)
			}
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := f.store.CaptureAssetBundle(t.Context(), f.root.ID, []AssetInput{{Path: "native-plan.json", Mode: 0600, Data: raw}})
			if err != nil {
				t.Fatal(err)
			}
			binding := *f.snap.NativePlan
			binding.Record = bundle
			if _, _, err := f.store.restoreNativePlan(t.Context(), &binding); err == nil || strings.Contains(err.Error(), "ghp_") {
				t.Fatal("invalid record accepted or leaked", err)
			}
		})
	}
}

func TestNativePlanRetentionLegacyAndStrictMarkerDecoding(t *testing.T) {
	f := nativeRetentionFixture(t)
	legacy := &Run{ID: randomID(), Version: 1, WorkflowRef: f.root.WorkflowRef, Status: RunStatusSucceeded}
	snap := Snapshot{Version: 1, Metadata: map[string]any{"origin_run_id": legacy.ID}}
	if err := f.store.Admit(t.Context(), legacy, snap); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.Load(t.Context(), legacy.ID); err != nil {
		t.Fatal("legacy load changed", err)
	}
	if err := nativePlanReadOnly(t, f.store, func() error { return f.store.verifyNativePlan(t.Context(), legacy.ID, nil) }); err != nil {
		t.Fatal("legacy requires engine", err)
	}
	b, _ := marshalRunRecord(f.root)
	p, _ := json.Marshal(f.snap)
	for _, variant := range []string{"run-duplicate", "snapshot-duplicate", "case-alias", "empty-marker", "null-marker", "empty-marker-alias", "null-marker-alias", "unknown-version"} {
		t.Run(variant, func(t *testing.T) {
			rawRun, rawSnap := bytes.Clone(b), bytes.Clone(p)
			switch variant {
			case "run-duplicate":
				rawRun = append([]byte(`{"native_plan_sha":"`), []byte(f.root.NativePlanSHA+`",`)...)
				rawRun = append(rawRun, b[1:]...)
			case "snapshot-duplicate":
				rawSnap = append([]byte(`{"version":2,`), p[1:]...)
			case "case-alias":
				rawSnap = append([]byte(`{"Version":2,`), p[1:]...)
			case "empty-marker":
				rawRun = []byte(`{"id":"legacy","native_plan_sha":""}`)
				rawSnap = []byte(`{"version":1}`)
			case "null-marker":
				rawRun = []byte(`{"id":"legacy"}`)
				rawSnap = []byte(`{"version":1,"native_plan":null}`)
			case "empty-marker-alias":
				rawRun = []byte(`{"id":"legacy","NATIVE_PLAN_SHA":""}`)
				rawSnap = []byte(`{"version":1}`)
			case "null-marker-alias":
				rawRun = []byte(`{"id":"legacy"}`)
				rawSnap = []byte(`{"version":1,"NATIVE_PLAN":null}`)
			case "unknown-version":
				rawSnap = bytes.Replace(p, []byte(`"version":2`), []byte(`"version":3`), 1)
			}
			if _, _, err := decodeNativePlanCheckpoint(rawRun, rawSnap, 1, "", true); err == nil {
				t.Fatal("stripped/duplicate marker accepted")
			}
		})
	}
}

func TestNativePlanRetentionStagingRefusalsPrecedeAssets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine json.RawMessage
	}{
		{"nil", nil}, {"null", []byte(`null`)}, {"scalar", []byte(`true`)},
		{"duplicate", []byte(`{"x":1,"\u0078":2}`)},
		{"credential", []byte(`{"engine":"ghp_123456789012345678901234567890"}`)},
		{"oversize", []byte(strings.Repeat("x", 1<<20+1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := retainedAssetStore(t)
			capture, err := CaptureNativePlan(t.Context(), capturedClosureFixture())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.stageNativePlan(t.Context(), randomID(), strings.Repeat("a", 64), "workflows/main.yml", capture, tc.engine); err == nil {
				t.Fatal("invalid engine record staged")
			}
			if _, err := os.Lstat(filepath.Join(s.Dir, "assets")); !os.IsNotExist(err) {
				t.Fatal("invalid record reached asset staging", err)
			}
		})
	}
}

func TestNativePlanRetentionInvalidAdmissionIsAtomicAndCancellationIsReadOnly(t *testing.T) {
	f := nativeRetentionFixture(t)
	for _, variant := range []string{"different-sha", "different-owner"} {
		t.Run(variant, func(t *testing.T) {
			r := *f.root
			r.ID = randomID()
			snap := f.snap
			snap.Metadata = map[string]any{"origin_run_id": r.ID}
			if variant == "different-sha" {
				r.NativePlanSHA = strings.Repeat("b", 64)
				snap.Metadata = f.snap.Metadata
			}
			if err := f.store.Admit(t.Context(), &r, snap); err == nil {
				t.Fatal("invalid binding admitted")
			}
			for _, table := range []string{"runs", "executions", "run_helper_assets", "events"} {
				column := "run_id"
				if table == "runs" {
					column = "id"
				}
				var count int
				if err := f.store.db.QueryRow("SELECT count(*) FROM "+table+" WHERE "+column+"=?", r.ID).Scan(&count); err != nil || count != 0 {
					t.Fatal("partial invalid admission", table, count, err)
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := nativePlanReadOnly(t, f.store, func() error { return f.store.verifyNativePlan(ctx, f.root.ID, f.engine) }); err == nil || len(f.engine.calls) != 0 {
		t.Fatal("cancellation reached engine", err)
	}
}

func TestNativePlanOriginDeletionPreservesRetainedFamily(t *testing.T) {
	f := nativeRetentionFixture(t)
	if err := f.store.Delete(t.Context(), f.root.ID); err == nil {
		t.Fatal("origin deleted with retained descendants")
	}
	for _, id := range []string{f.root.ID, f.child.ID} {
		if err := f.store.verifyNativePlan(t.Context(), id, f.engine); err != nil {
			t.Fatal("deletion attempt stranded native family", id, err)
		}
	}
	// Individual child retirement remains possible, followed by its origin.
	if err := f.store.Delete(t.Context(), f.child.ID); err != nil {
		t.Fatal("terminal child could not be deleted", err)
	}
	if err := f.store.Delete(t.Context(), f.root.ID); err != nil {
		t.Fatal("childless origin could not be deleted", err)
	}
}

func TestNativePlanOriginDeletionRejectsDamagedFamily(t *testing.T) {
	for _, variant := range []string{"root-markers-stripped", "all-markers-stripped", "record-missing", "null-marker", "case-alias-marker", "malformed-checkpoint"} {
		t.Run(variant, func(t *testing.T) {
			f := nativeRetentionFixture(t)
			ids := []string{f.root.ID, f.child.ID}
			if variant == "root-markers-stripped" {
				ids = ids[:1]
			}
			for _, id := range ids {
				if _, err := f.store.db.Exec(`UPDATE runs SET record=json_remove(record,'$.native_plan_sha','$.native_plan_owner'),snapshot=json_set(json_remove(snapshot,'$.native_plan'),'$.version',1) WHERE id=?`, id); err != nil {
					t.Fatal(err)
				}
			}
			switch variant {
			case "record-missing":
				dir, err := f.store.assetBundleDirectory(f.snap.NativePlan.Record)
				if err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(dir, "files", "native-plan.json")
				if err := os.Chmod(filepath.Dir(name), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			case "null-marker", "case-alias-marker", "malformed-checkpoint":
				// Remove asset witnesses to exercise checkpoint classification
				// independently of the retained native-record fallback.
				if _, err := f.store.db.Exec("DELETE FROM run_helper_assets WHERE run_id IN (?,?)", f.root.ID, f.child.ID); err != nil {
					t.Fatal(err)
				}
				raw := `{"native_plan_owner":null}`
				if variant == "case-alias-marker" {
					raw = `{"NATIVE_PLAN_SHA":""}`
				} else if variant == "malformed-checkpoint" {
					raw = `{`
				}
				if _, err := f.store.db.Exec("UPDATE runs SET record=? WHERE id=?", raw, f.child.ID); err != nil {
					t.Fatal(err)
				}
			}
			var before, after int
			if err := f.store.db.QueryRow("SELECT total_changes()").Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := f.store.Delete(t.Context(), f.root.ID); err == nil {
				t.Fatal("damaged native family lost its origin")
			}
			if err := f.store.db.QueryRow("SELECT total_changes()").Scan(&after); err != nil || before != after {
				t.Fatal("rejected deletion changed the journal", before, after, err)
			}
		})
	}
}

// A journal admitted while every asset is intact remains a deletion receipt
// after its own asset-removal boundary. It never authorizes ordinary reads.
func TestNativeRetentionCompletesAfterInterruptedAssetRemoval(t *testing.T) {
	f := nativeRetentionFixture(t)
	f.store.configureNativePlanVerifier(f.engine)
	owner, err := ownership.Own(f.store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx := t.Context()
	if _, err := f.store.RetentionRuns(ctx, f.root.ID, owner); err == nil {
		t.Fatal("unadmitted retirement accepted")
	}
	directory := filepath.Join(f.store.Dir, "assets", f.root.ID)
	record, err := f.store.BeginRetention(ctx, Retention{OriginID: f.root.ID, Root: filepath.Dir(f.store.Dir), Removals: []Removal{{Kind: "directory", Path: directory, State: "planned"}}}, owner)
	if err != nil {
		t.Fatal(err)
	}
	record.State, record.Removals[0].State = "removing", "removing"
	if err := f.store.SaveRetention(ctx, record, owner); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RemoveRetainedAssetOrigin(ctx, f.root.ID, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatal("assets remain", err)
	}
	if _, _, err := f.store.Load(ctx, f.root.ID); err == nil {
		t.Fatal("retirement enabled ordinary native reads without assets")
	}
	// A retry sees the pre-removal journal, even though removal already happened.
	record, err = f.store.BeginRetention(ctx, record, owner)
	if err != nil {
		t.Fatal("resume admitted retirement", err)
	}
	if err := f.store.RemoveRetainedAssetOrigin(ctx, f.root.ID, owner); err != nil {
		t.Fatal("repeat asset removal", err)
	}
	if _, err := f.store.RetentionRuns(ctx, f.root.ID, nil); err == nil {
		t.Fatal("unowned retirement accepted")
	}
	// Recheck live family state even after admission; a receipt cannot erase work.
	if _, err := f.store.db.Exec("UPDATE runs SET status='running', record=json_set(CAST(record AS TEXT),'$.status','running') WHERE id=?", f.child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RetentionRuns(ctx, f.root.ID, owner); err == nil {
		t.Fatal("active descendant erased")
	}
	if _, err := f.store.db.Exec("UPDATE runs SET status='succeeded', record=json_set(CAST(record AS TEXT),'$.status','succeeded') WHERE id=?", f.child.ID); err != nil {
		t.Fatal(err)
	}
	record.State, record.Removals[0].State = "database", "removed"
	if err := f.store.SaveRetention(ctx, record, owner); err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishRetention(ctx, record, owner); err != nil {
		t.Fatal(err)
	}
	tombstone, err := f.store.Retention(ctx, f.root.ID)
	if err != nil || tombstone.State != "complete" {
		t.Fatal(tombstone, err)
	}
	var remaining int
	if err := f.store.db.QueryRow("SELECT count(*) FROM runs WHERE id=? OR origin_id=?", f.root.ID, f.root.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("family remains", remaining, err)
	}
}

func TestNativeRetentionAdmissionRequiresIntactVerifiedAssets(t *testing.T) {
	f := nativeRetentionFixture(t)
	f.store.configureNativePlanVerifier(f.engine)
	owner, err := ownership.Own(f.store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	f.engine.deny = true
	if _, err := f.store.BeginRetention(t.Context(), Retention{OriginID: f.root.ID, Root: filepath.Dir(f.store.Dir)}, owner); err == nil {
		t.Fatal("unverified assets admitted")
	}
	if _, err := f.store.Retention(t.Context(), f.root.ID); err == nil {
		t.Fatal("failed admission retained receipt")
	}
	if _, err := os.Stat(filepath.Join(f.store.Dir, "assets", f.root.ID)); err != nil {
		t.Fatal("failed admission removed assets", err)
	}
}
