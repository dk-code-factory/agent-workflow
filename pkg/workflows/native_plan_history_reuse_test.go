package workflows

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Real parser/capture/executor/SQLite records; only engine controls and command
// effects are SCRIPTED. This does not certify a provider or external runtime.
type reuseHistoryEngine struct {
	*envelopeExecutionEngine
	currentCalls, histories int
}

func (e *reuseHistoryEngine) PrepareNativePlanVerification(context.Context, *NativePlanCapture, json.RawMessage, string) (NativePlanVerifier, error) {
	e.currentCalls++
	return nil, nativePlanInvalid()
}
func (e *reuseHistoryEngine) PrepareNativePlanHistory(context.Context, *NativePlanCapture, json.RawMessage, string) (NativePlanVerifier, error) {
	e.histories++
	return e.envelopeExecutionEngine, nil
}

func completedReuseHistoryFixture(t *testing.T, variant string) (*SQLiteStore, *reuseHistoryEngine, *boundCommandBoundary, *Run) {
	t.Helper()
	definition := "parameters: {text: {type: string, required: true}}\n    step: {run: '${{ parameters.text }}', shell: sh}"
	binding := "with: {text: forbidden-live-command}"
	if variant == "no-parameters" {
		definition = "step: {run: forbidden-live-command, shell: sh}"
		binding = ""
	}
	source := "step-definitions:\n  check:\n    " + definition + "\njobs:\n  work:\n    steps:\n      - {id: prepare, run: forbidden-live-command, shell: sh}\n      - {id: use, use-definition: check, " + binding + "}\n      - {id: skip, use-definition: check, if: 'false', " + binding + "}\n  call: {needs: work, uses: workflows/child.yml}\n"
	// Reuse belongs to ENTRY; called-workflow reuse has an independent refusal.
	child := "on: {workflow_call: {}}\njobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}\n"
	e, old, original, effects, req := envelopeBoundFixture(t, source, child)
	run, err := e.Run(t.Context(), req)
	if err != nil || run.Status != RunStatusSucceeded || effects.calls != 3 {
		t.Fatal("genuine source admission/execution fixture failed", run, err, effects.calls)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenSQLite(old.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	engine := &reuseHistoryEngine{envelopeExecutionEngine: original}
	next := &Executor{Store: store, Agents: engine, Boundary: effects, Workers: &WorkerManager{}, WorkspaceDir: e.WorkspaceDir, MaxParallel: 4}
	if err := next.ConfigureNativePlanVerification(); err != nil {
		t.Fatal(err)
	}
	return store, engine, effects, run
}

func reuseHistoryRows(t *testing.T, store *SQLiteStore) (string, int) {
	t.Helper()
	rows, err := store.db.Query("SELECT id,record,snapshot,generation,owner,status FROM runs ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var records []any
	for rows.Next() {
		var id, owner, status string
		var record, snapshot []byte
		var generation int64
		if err := rows.Scan(&id, &record, &snapshot, &generation, &owner, &status); err != nil {
			t.Fatal(err)
		}
		records = append(records, []any{id, string(record), string(snapshot), generation, owner, status})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	var changes int
	if err := store.db.QueryRow("SELECT total_changes()").Scan(&changes); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), changes
}

func requireReuseHistoryReadOnly(t *testing.T, store *SQLiteStore, engine *reuseHistoryEngine, effects *boundCommandBoundary, before string, changes int, calls int, secrets int32) {
	t.Helper()
	after, afterChanges := reuseHistoryRows(t, store)
	if after != before || afterChanges != changes || effects.calls != calls || engine.secretReads.Load() != secrets || engine.nativeCalls.Load() != 0 {
		t.Fatal("historical observation mutated rows or executed effects/credentials")
	}
}

func TestNativeHistoryDeclaredStepReuse(t *testing.T) {
	for _, variant := range []string{"typed-literal-and-skipped", "no-parameters"} {
		t.Run(variant, func(t *testing.T) {
			store, engine, effects, root := completedReuseHistoryFixture(t, variant)
			run, snap, _, err := store.loadNativePlanCheckpoint(t.Context(), root.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range snap.Definitions[root.WorkflowRef].Jobs["work"].Steps {
				actual := run.Jobs["work"].Steps[step.ID]
				if step.ID == "prepare" {
					if actual.Reuse != nil {
						t.Fatal("plain step acquired reuse")
					}
				} else if step.Reuse == nil || !JSONValuesEqual(step.Reuse, actual.Reuse) || step.Reuse.Definition != "check" || step.Reuse.Instance != step.ID || step.Reuse.DefinitionLine <= 0 || step.Reuse.UseLine <= 0 {
					t.Fatal("parser/executor did not retain genuine source provenance", step, actual)
				}
			}
			if run.Jobs["work"].Steps["skip"].Status != RunStatusSkipped {
				t.Fatal("genuine skip was not retained")
			}
			before, changes := reuseHistoryRows(t, store)
			calls, secrets := effects.calls, engine.secretReads.Load()
			stamp, eligible, err := store.completedNativeHistory(t.Context(), root.ID)
			if err != nil || !eligible || stamp == "" {
				t.Fatal("genuine matching declared reuse completion rejected", err, eligible)
			}
			loaded, _, err := store.Load(t.Context(), root.ID)
			if err != nil || loaded.ID != root.ID || engine.histories == 0 || engine.currentCalls == 0 {
				t.Fatal("full original history/source gate rejected genuine reuse", err)
			}
			requireReuseHistoryReadOnly(t, store, engine, effects, before, changes, calls, secrets)
		})
	}
}

func rewriteReuseHistory(t *testing.T, store *SQLiteStore, root *Run, mutate func(*Job, *JobExecution)) {
	t.Helper()
	run, snap, _, err := store.loadNativePlanCheckpoint(t.Context(), root.ID)
	if err != nil {
		t.Fatal(err)
	}
	workflow := snap.Definitions[root.WorkflowRef]
	declaration, result := workflow.Jobs["work"], run.Jobs["work"]
	mutate(&declaration, &result)
	result.Iterations[0].Steps = result.Steps
	workflow.Jobs["work"], run.Jobs["work"] = declaration, result
	snap.Hashes, err = nativeSnapshotHashes(snap.Definitions)
	if err != nil {
		t.Fatal(err)
	}
	record, err := marshalRunRecord(run)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("UPDATE runs SET record=?,snapshot=? WHERE id=?", record, snapshot, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.loadNativePlanCheckpoint(t.Context(), root.ID); err != nil {
		t.Fatal("stimulus broke canonical checkpoint decoding", err)
	}
}

func TestNativeHistoryDeclaredStepReuseRefusesForeignProvenance(t *testing.T) {
	for _, injury := range []string{"dropped", "unexpected", "definition", "instance", "definition-line", "use-line", "parameters", "bindings", "skipped"} {
		t.Run(injury, func(t *testing.T) {
			store, engine, effects, root := completedReuseHistoryFixture(t, "typed")
			rewriteReuseHistory(t, store, root, func(_ *Job, job *JobExecution) {
				id := "use"
				if injury == "unexpected" {
					id = "prepare"
				} else if injury == "skipped" {
					id = "skip"
				}
				step := job.Steps[id]
				// JSON copy avoids aliasing the separate declared source oracle.
				raw, _ := json.Marshal(job.Steps["use"].Reuse)
				if err := json.Unmarshal(raw, &step.Reuse); err != nil {
					t.Fatal(err)
				}
				switch injury {
				case "dropped":
					step.Reuse = nil
				case "definition", "skipped":
					step.Reuse.Definition = "other"
				case "instance":
					step.Reuse.Instance = "other"
				case "definition-line":
					step.Reuse.DefinitionLine++
				case "use-line":
					step.Reuse.UseLine++
				case "parameters":
					step.Reuse.Parameters["text"] = Input{Type: "number", Required: true}
				case "bindings":
					step.Reuse.Bindings["text"] = "other"
				}
				job.Steps[id] = step
			})
			before, changes := reuseHistoryRows(t, store)
			calls, secrets := effects.calls, engine.secretReads.Load()
			if _, eligible, err := store.completedNativeHistory(t.Context(), root.ID); err == nil && eligible {
				t.Fatal("foreign provenance qualified", injury)
			}
			if _, _, err := store.Load(t.Context(), root.ID); err == nil {
				t.Fatal("foreign provenance escaped full history gate", injury)
			}
			requireReuseHistoryReadOnly(t, store, engine, effects, before, changes, calls, secrets)
		})
	}
}

func TestNativeHistoryReuseBindingAndSourceBoundary(t *testing.T) {
	for _, injury := range []string{"schema-type", "secret-binding", "self-binding", "paired-source-tamper"} {
		t.Run(injury, func(t *testing.T) {
			store, engine, effects, root := completedReuseHistoryFixture(t, "typed")
			rewriteReuseHistory(t, store, root, func(job *Job, result *JobExecution) {
				step := &job.Steps[1]
				switch injury {
				case "schema-type":
					step.Reuse.Parameters["text"] = Input{Type: "number", Required: true}
				case "secret-binding":
					step.Reuse.Bindings["text"] = "${{ secrets.private }}"
				case "self-binding":
					step.Reuse.Bindings["text"] = "${{ steps.use.outputs.stdout }}"
				case "paired-source-tamper":
					step.Reuse.Definition = "changed-in-both"
				}
				st := result.Steps["use"]
				st.Reuse = step.Reuse
				result.Steps["use"] = st
			})
			before, changes := reuseHistoryRows(t, store)
			calls, secrets := effects.calls, engine.secretReads.Load()
			_, eligible, err := store.completedNativeHistory(t.Context(), root.ID)
			if injury == "paired-source-tamper" {
				if err != nil || !eligible {
					t.Fatal("paired source stimulus did not reach independent sealed-source gate", err)
				}
			} else if err == nil && eligible {
				t.Fatal("invalid executed binding qualified", injury)
			}
			if _, _, err := store.Load(t.Context(), root.ID); err == nil || !strings.Contains(err.Error(), "native_plan") {
				t.Fatal("damaged declaration escaped original full source gate", injury, err)
			}
			requireReuseHistoryReadOnly(t, store, engine, effects, before, changes, calls, secrets)
		})
	}
}
