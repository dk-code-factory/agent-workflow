package clirunner

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type actualEffectProbe struct {
	factories, preflights, providers int
	current                          *Runner
}

// Only configured command boundaries execute in these fixtures. Role restoration
// delegates to the actual Runner and preserves its real configuration comparison.
type actualEffectRunner struct {
	*Runner
	probe *actualEffectProbe
}

func (r *actualEffectRunner) RunnerForRoles(raw json.RawMessage) (workflows.AgentRunner, error) {
	r.probe.factories++
	runner, err := r.Runner.RunnerForRoles(raw)
	if err != nil {
		return nil, err
	}
	r.probe.current = runner.(*Runner)
	return &actualEffectRunner{Runner: runner.(*Runner), probe: r.probe}, nil
}

func TestNativeExecutionActualStaticReplacementRunnerRejectsBeforeRestore(t *testing.T) {
	requireRecordedBoundEngine(t)
	for _, change := range []string{"model", "tools", "runtime"} {
		for _, retry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retry=%t", change, retry), func(t *testing.T) {
				request := nativePlanFixture()
				request.Workspace = filepath.Join(t.TempDir(), "absent")
				replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
				report := InspectPlan(t.Context(), request)
				bound, err := BindNativePlan(t.Context(), request, report.Identity)
				if err != nil {
					t.Fatal(err)
				}
				runner, err := NativePlanRunner(t.Context(), bound)
				if err != nil {
					t.Fatal(err)
				}
				store, err := workflows.OpenSQLite(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = store.Close()
					_ = filepath.WalkDir(filepath.Join(store.Dir, "assets"), func(name string, entry os.DirEntry, err error) error {
						if err == nil && entry.IsDir() {
							return os.Chmod(name, 0700)
						}
						return err
					})
				})
				preflights := 0
				e := &workflows.Executor{Store: store, Agents: nativeStoragePrerequisiteBoundary{Runner: runner, preflights: &preflights}, Workers: &workflows.WorkerManager{}, WorkspaceDir: request.Workspace, MaxParallel: 4}
				run, err := e.Prepare(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
				if err != nil {
					t.Fatal(err)
				}
				_, before, err := store.Load(t.Context(), run.ID)
				if err != nil {
					t.Fatal(err)
				}
				foreign, err := NativePlanRunner(t.Context(), bound)
				if err != nil {
					t.Fatal(err)
				}
				role := foreign.Config.Agents[foreign.Config.NativeRole()]
				switch change {
				case "model":
					role.Model = "replacement-model"
				case "tools":
					role.Tools = []string{"Read"}
				case "runtime":
					foreign.Config.AgentRuntime = "writer"
				}
				foreign.Config.Agents[foreign.Config.NativeRole()] = role
				current := &actualInitialAdmissionProbe{Runner: foreign}
				replacement := *e
				replacement.Agents = current
				if resumed, err := replacement.Resume(t.Context(), run.ID, nil, retry); err == nil || resumed != nil || current.factories != 0 || current.preflights != 0 {
					t.Fatal("static replacement lost current configured controls", resumed, err, current)
				}
				after, snapshot, err := store.Load(t.Context(), run.ID)
				if err != nil || after.Generation != run.Generation || after.Status != run.Status || !workflows.JSONValuesEqual(before, snapshot) || preflights != 1 {
					t.Fatal("static rejection changed original admission", after, err, preflights)
				}
			})
		}
	}
}

func TestNativeExecutionActualCurrentEngineChangeBetweenEffectsRejects(t *testing.T) {
	for _, lifecycle := range []bool{false, true} {
		t.Run(fmt.Sprintf("lifecycle=%t", lifecycle), func(t *testing.T) { testActualCurrentEngineChangeBetweenEffects(t, lifecycle) })
	}
}

func testActualCurrentEngineChangeBetweenEffects(t *testing.T, lifecycle bool) {
	t.Helper()

	source := "jobs: {work: {steps: [{id: first, run: fixture-command, shell: sh}, {id: second, run: fixture-command, shell: sh}]}}"
	if lifecycle {
		source = "jobs: {work: {steps: [{id: parent, run: fixture-command, shell: sh, finally: [{id: child, run: fixture-command, shell: sh}]}]}}"
	}
	e, store, engine, boundary, bound := actualEffectSourceFixture(t, source, 1024)
	run, err := e.Prepare(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
	if err != nil {
		t.Fatal(err)
	}
	_, before, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	boundary.after = func(call int) error {
		if call == 1 {
			current := engine.probe.current
			if current == nil || current == engine.Runner {
				return fmt.Errorf("effect runner was not independently restored")
			}
			role := current.Config.Agents[current.Config.NativeRole()]
			role.Tools = []string{"Read"}
			current.Config.Agents[current.Config.NativeRole()] = role
		}
		return nil
	}
	result, err := e.Resume(t.Context(), run.ID, nil, false)
	if err == nil || result == nil || boundary.calls != 1 || engine.probe.providers != 0 {
		t.Fatal("changed imminent runner configuration reached another effect", result, err, boundary.calls)
	}
	_, after, err := store.Load(t.Context(), run.ID)
	if err != nil || !workflows.JSONValuesEqual(before.NativePlan, after.NativePlan) {
		t.Fatal("rejection replaced original occurrence identity", err)
	}
}

func (r *actualEffectRunner) Preflight(ctx context.Context, roles []string) error {
	r.probe.preflights++
	if len(roles) != 0 {
		return fmt.Errorf("command-only fixture attempted provider preflight")
	}
	return r.Runner.Preflight(ctx, roles)
}
func (r *actualEffectRunner) RunAgent(context.Context, workflows.AgentRequest) (map[string]any, error) {
	r.probe.providers++
	return nil, fmt.Errorf("command-only fixture attempted a provider turn")
}

type actualEffectBoundary struct {
	calls  int
	deny   bool
	after  func(int) error
	result map[string]any
}

func (*actualEffectBoundary) NativePlanBoundaryIdentity() string                    { return "actual-effect-fixture-v1" }
func (*actualEffectBoundary) CheckPolicy(runtimeexec.Policy) error                  { return nil }
func (*actualEffectBoundary) CheckDefinitions(map[string]*workflows.Workflow) error { return nil }
func (b *actualEffectBoundary) RunCommand(context.Context, workflows.CommandRequest) (map[string]any, error) {
	b.calls++
	if b.after != nil {
		if err := b.after(b.calls); err != nil {
			return nil, err
		}
	}
	if b.deny {
		return nil, fmt.Errorf("fixture acknowledgement lost")
	}
	if b.result != nil {
		return b.result, nil
	}
	return map[string]any{"stdout": "fixture-completed"}, nil
}

func actualEffectFixture(t *testing.T, count, sourceBytes int) (*workflows.Executor, *workflows.SQLiteStore, *actualEffectRunner, *actualEffectBoundary, *workflows.NativePlanExecution) {
	t.Helper()
	var source strings.Builder
	source.WriteString("jobs:\n  work:\n    steps:\n")
	for i := 0; i < count; i++ {
		fmt.Fprintf(&source, "      - {id: command%d, run: fixture-command, shell: sh}\n", i)
	}
	return actualEffectSourceFixture(t, source.String(), sourceBytes)
}

func actualEffectSourceFixture(t *testing.T, source string, sourceBytes int, edits ...func(*PlanAdmissionRequest)) (*workflows.Executor, *workflows.SQLiteStore, *actualEffectRunner, *actualEffectBoundary, *workflows.NativePlanExecution) {
	t.Helper()
	requireRecordedBoundEngine(t)
	request := nativePlanFixture()
	request.Workspace = filepath.Join(t.TempDir(), "absent")
	request.InputsClassification = "nonsecret"
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1, BoundaryIdentity: "actual-effect-fixture-v1"}
	replacePlanSource(&request, request.Workflow, func(string) string { return source })
	addPlanSource(&request, "effect-resource.txt", strings.Repeat("x", sourceBytes))
	for _, edit := range edits {
		edit(&request)
	}
	report := InspectPlan(t.Context(), request)
	if !report.Bound {
		t.Fatal(report)
	}
	bound, err := BindNativePlan(t.Context(), request, report.Identity)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NativePlanRunner(t.Context(), bound)
	if err != nil {
		t.Fatal(err)
	}
	probe := &actualEffectRunner{Runner: runner, probe: &actualEffectProbe{}}
	store, err := workflows.OpenSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = store.Close()
		_ = filepath.WalkDir(filepath.Join(store.Dir, "assets"), func(name string, entry os.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(name, 0700)
			}
			return err
		})
	})
	boundary := &actualEffectBoundary{}
	e := &workflows.Executor{Store: store, Agents: probe, CommandExecution: runner.Config.CommandExecutionPolicy(), Boundary: boundary, Workers: &workflows.WorkerManager{}, WorkspaceDir: request.Workspace, MaxParallel: 4}
	return e, store, probe, boundary, bound
}

func TestNativeExecutionActualReplacementRunnerRejectsBeforeRestoreOrQueue(t *testing.T) {
	for _, state := range []string{"queued", "completed", "uncertain"} {
		for _, change := range []string{"model", "tools", "runtime"} {
			for _, retry := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/retry=%t", state, change, retry), func(t *testing.T) {
					e, store, installed, boundary, bound := actualEffectFixture(t, 1, 128)
					var run *workflows.Run
					var err error
					if state == "queued" {
						run, err = e.Prepare(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
					} else {
						boundary.deny = state == "uncertain"
						run, err = e.Run(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
					}
					if run == nil || (err != nil) != (state == "uncertain") {
						t.Fatal(run, err)
					}
					before, snapshot, err := store.Load(t.Context(), run.ID)
					if err != nil {
						t.Fatal(err)
					}
					original, _ := json.Marshal([]any{before, snapshot})
					foreign, err := NativePlanRunner(t.Context(), bound)
					if err != nil {
						t.Fatal(err)
					}
					role := foreign.Config.Agents[foreign.Config.NativeRole()]
					switch change {
					case "model":
						role.Model = "replacement-model"
					case "tools":
						role.Tools = []string{"Read"}
					case "runtime":
						foreign.Config.AgentRuntime = "writer"
					}
					foreign.Config.Agents[foreign.Config.NativeRole()] = role
					current := &actualEffectRunner{Runner: foreign, probe: &actualEffectProbe{}}
					replacement := *e
					replacement.Agents = current
					calls := boundary.calls
					factories, preflights := installed.probe.factories, installed.probe.preflights
					if resumed, err := replacement.Resume(t.Context(), run.ID, nil, retry); err == nil || resumed != nil {
						t.Fatal("replacement configuration was overwritten before verification", resumed, err)
					}
					if current.probe.factories != 0 || current.probe.preflights != 0 || current.probe.providers != 0 || installed.probe.factories != factories || installed.probe.preflights != preflights || boundary.calls != calls {
						t.Fatal("changed current engine reached restoration, probes or effects", current.probe, installed.probe, boundary.calls)
					}
					after, retained, err := store.Load(t.Context(), run.ID)
					encoded, _ := json.Marshal([]any{after, retained})
					if err != nil || string(encoded) != string(original) || before.Owner != after.Owner {
						t.Fatal("rejected replacement changed queued/completed/uncertain admission", err)
					}
					correct, err := NativePlanRunner(t.Context(), bound)
					if err != nil {
						t.Fatal(err)
					}
					replacement.Agents = &actualEffectRunner{Runner: correct, probe: &actualEffectProbe{}}
					if err := replacement.VerifyNativePlan(t.Context(), run.ID); err != nil {
						t.Fatal("original configuration no longer verifies", err)
					}
					if state == "queued" || state == "completed" {
						done, err := replacement.Resume(t.Context(), run.ID, nil, false)
						if err != nil || done == nil || done.Status != workflows.RunStatusSucceeded || boundary.calls != 1 {
							t.Fatal("valid replacement could not continue/reuse", done, err, boundary.calls)
						}
					}
				})
			}
		}
	}
}

func terminalNestedHistoryFixture(t *testing.T) (*workflows.Executor, *workflows.SQLiteStore, *Runner, *actualEffectBoundary, *workflows.NativePlanExecution, *workflows.Run) {
	t.Helper()
	source := `jobs:
  prepare:
    steps: [{id: fixed, run: fixture-command, shell: sh}]
    outputs: {stages: '${{ steps.fixed.outputs.stages }}'}
  stage:
    needs: prepare
    uses: workflows/stage.yml
    for-each: {items: '${{ needs.prepare.outputs.stages }}', key: '${{ item.id }}', concurrency: 1}
    with: {stage: '${{ item }}'}
`
	e, store, engine, boundary, bound := actualEffectSourceFixture(t, source, 64, func(r *PlanAdmissionRequest) {
		addPlanSource(r, "workflows/stage.yml", `on: {workflow_call: {inputs: {stage: {type: object, required: true}}}}
jobs:
  group:
    uses: workflows/group.yml
    for-each: {items: '${{ inputs.stage.groups }}', key: '${{ item.id }}', concurrency: 1}
    with: {group: '${{ item }}'}
`)
		addPlanSource(r, "workflows/group.yml", `on: {workflow_call: {inputs: {group: {type: object, required: true}}}}
jobs:
  task:
    uses: workflows/task.yml
    for-each: {items: '${{ inputs.group.tasks }}', key: '${{ item.id }}', concurrency: 1}
    with: {task: '${{ item.id }}'}
`)
		addPlanSource(r, "workflows/task.yml", `on: {workflow_call: {inputs: {task: {type: string, required: true}}}}
jobs:
  native: {uses: workflows/leaf.yml}
  skipped: {if: '${{ false }}', steps: [{id: absent, run: never, shell: sh}]}
`)
		addPlanSource(r, "workflows/leaf.yml", `on: {workflow_call: {}}
jobs: {work: {steps: [{id: fixed, run: fixture-command, shell: sh}]}}`)
	})
	boundary.result = map[string]any{"stages": []any{map[string]any{"id": "stage", "groups": []any{map[string]any{"id": "group", "tasks": []any{map[string]any{"id": "task"}}}}}}}
	run, err := e.Run(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
	if err != nil || run.Status != workflows.RunStatusSucceeded {
		t.Fatal(run, err)
	}
	if boundary.calls != 2 || engine.probe.providers != 0 {
		t.Fatal("not deterministic command-only completion", boundary.calls)
	}
	dir := store.Dir
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	replacement, err := workflows.OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replacement.Close() })
	current, err := NativePlanRunner(t.Context(), bound)
	if err != nil {
		t.Fatal(err)
	}
	sibling := current.Config.Agents["writer"]
	sibling.Model = "unused-B-model"
	current.Config.Agents["writer"] = sibling
	next := &workflows.Executor{Store: replacement, Agents: current, CommandExecution: current.Config.CommandExecutionPolicy(), Boundary: boundary, Workers: &workflows.WorkerManager{}, WorkspaceDir: e.WorkspaceDir, MaxParallel: 4}
	if err := next.ConfigureNativePlanVerification(); err != nil {
		t.Fatal(err)
	}
	return next, replacement, current, boundary, bound, run
}

func TestNativeTerminalHistoryNestedCurrentIsolation(t *testing.T) {
	next, store, current, boundary, bound, run := terminalNestedHistoryFixture(t)
	db := terminalHistoryDB(t, store)
	before := terminalHistoryRows(t, db, run.ID)
	loaded, _, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal("genuine completed nested family rejected under current unused-role delta", err)
	}
	// A successful historical read cannot authorize even an otherwise successful
	// no-op resume, or transfer ownership using a forged caller status.
	oldOwner := loaded.Owner
	loaded.Status = workflows.RunStatusRunning
	if err := store.Claim(t.Context(), loaded, workflows.RunStatusSucceeded); err == nil || loaded.Owner != oldOwner {
		t.Fatal("history authorized direct Claim or mutated caller owner", err)
	}
	if _, err := store.QueueResume(t.Context(), run.ID, "", false, 8); err == nil {
		t.Fatal("history authorized succeeded no-op resume")
	}
	if _, err := next.Resume(t.Context(), run.ID, nil, false); err == nil {
		t.Fatal("history authorized executor resume")
	}
	if boundary.calls != 2 || terminalHistoryRows(t, db, run.ID) != before {
		t.Fatal("read or rejected mutation changed A records/effects")
	}
	// Fresh B is actually inspected and admitted using B's complete configuration,
	// while A remains an independently readable, immutable captured family.
	original, err := restorePlanVerification(t.Context(), bound.Capture, bound.Engine)
	if err != nil {
		t.Fatal(err)
	}
	request := original.request
	replacePlanSource(&request, "agents.yml", func(s string) string { return strings.Replace(s, "model: writer-model", "model: unused-B-model", 1) })
	selection := current.InspectPlanRuntime(t.Context(), request)
	if selection.SelectionBinding != "actual-configured-runner" {
		t.Fatal("B did not authenticate current config", selection)
	}
	report := InspectPlan(t.Context(), request)
	if !report.Bound || report.Identity == bound.ExpectedIdentity {
		t.Fatal("B did not capture distinct global config", report)
	}
	fresh, err := BindNativePlan(t.Context(), request, report.Identity)
	if err != nil {
		t.Fatal(err)
	}
	b, err := next.Prepare(t.Context(), workflows.RunRequest{Ref: fresh.Entry, NativePlan: fresh})
	if err != nil || b.Status != workflows.RunStatusQueued || b.NativePlanSHA != report.Identity {
		t.Fatal("CURRENT B fresh admission rejected", b, err)
	}
	if _, _, err := store.Load(t.Context(), run.ID); err != nil {
		t.Fatal("A lost history after B admission", err)
	}
	if terminalHistoryRows(t, db, run.ID) != before || boundary.calls != 2 {
		t.Fatal("B admission changed original A or launched work")
	}
	replacePlanSource(&request, "agents.yml", func(s string) string { return strings.Replace(s, "model: unused-B-model", "model: forged-B-model", 1) })
	if selection := current.InspectPlanRuntime(t.Context(), request); selection.SelectionBinding == "actual-configured-runner" {
		t.Fatal("tampered B captured current authority")
	}
	tamperedReport := InspectPlan(t.Context(), request)
	tampered, err := BindNativePlan(t.Context(), request, tamperedReport.Identity)
	if err != nil {
		t.Fatal(err)
	}
	var beforeRuns, afterRuns int
	if err := db.QueryRow("SELECT count(*) FROM runs").Scan(&beforeRuns); err != nil {
		t.Fatal(err)
	}
	if _, err := next.Prepare(t.Context(), workflows.RunRequest{Ref: tampered.Entry, NativePlan: tampered}); err == nil {
		t.Fatal("tampered B passed CURRENT fresh admission")
	}
	if err := db.QueryRow("SELECT count(*) FROM runs").Scan(&afterRuns); err != nil || beforeRuns != afterRuns || boundary.calls != 2 {
		t.Fatal("tampered B created a root or effects", err)
	}
}

func terminalHistoryDB(t *testing.T, store *workflows.SQLiteStore) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(store.Dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
func terminalHistoryRows(t *testing.T, db *sql.DB, origin string) string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "SELECT id,status,record,snapshot,generation,owner FROM runs WHERE id=? OR origin_id=? ORDER BY id", origin, origin)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []any
	for rows.Next() {
		var id, status, owner string
		var record, snapshot []byte
		var generation int64
		if err := rows.Scan(&id, &status, &record, &snapshot, &generation, &owner); err != nil {
			t.Fatal(err)
		}
		out = append(out, []any{id, status, string(record), string(snapshot), generation, owner})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"events", "executions", "workers"} {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM "+table+" WHERE run_id IN (SELECT id FROM runs WHERE id=? OR origin_id=?)", origin, origin).Scan(&count); err != nil {
			t.Fatal(err)
		}
		out = append(out, count)
	}
	var messages int
	if err := db.QueryRow("SELECT count(*) FROM messages WHERE worker_id IN (SELECT id FROM workers WHERE run_id IN (SELECT id FROM runs WHERE id=? OR origin_id=?))", origin, origin).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	out = append(out, messages)
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestNativeTerminalHistoryCompletionRefusals(t *testing.T) {
	mutations := map[string]string{
		"root-sql-status":          `UPDATE runs SET status='running' WHERE id=?`,
		"child-sql-status":         `UPDATE runs SET status='running' WHERE origin_id=? AND id!=origin_id`,
		"unfinished-root":          `UPDATE runs SET record=json_set(CAST(record AS TEXT),'$.finished_at','0001-01-01T00:00:00Z') WHERE id=?`,
		"active-root":              `UPDATE runs SET status='running',record=json_set(CAST(record AS TEXT),'$.status','running') WHERE id=?`,
		"active-child":             `UPDATE runs SET status='running',record=json_set(CAST(record AS TEXT),'$.status','running') WHERE origin_id=? AND json_extract(CAST(record AS TEXT),'$.workflow_ref')='workflows/task.yml'`,
		"missing-job":              `UPDATE runs SET record=json_remove(CAST(record AS TEXT),'$.jobs.prepare') WHERE id=?`,
		"missing-step":             `UPDATE runs SET record=json_remove(CAST(record AS TEXT),'$.jobs.prepare.steps.fixed','$.jobs.prepare.iterations[0].steps.fixed') WHERE id=?`,
		"wrong-ordinary-iteration": `UPDATE runs SET record=json_set(CAST(record AS TEXT),'$.jobs.prepare.iterations[0].number',2) WHERE id=?`,
		"missing-ordered-result":   `DELETE FROM iteration_attempts WHERE run_id=? AND phase='result'`,
		"unexpected-ordered-phase": `UPDATE iteration_attempts SET phase='recovered' WHERE run_id=? AND phase='result'`,
		"second-physical-attempt":  `UPDATE iteration_attempts SET number=2 WHERE run_id=?`,
		"wrong-plan-fingerprint":   `UPDATE iteration_plans SET record=json_set(CAST(record AS TEXT),'$.fingerprint','forged') WHERE run_id=?`,
		"wrong-plan-input":         `UPDATE iteration_plans SET record=json_set(CAST(record AS TEXT),'$.items[0].inputs.stage.id','forged') WHERE run_id=?`,
		"extra-plan":               `INSERT INTO iteration_plans SELECT run_id,'unexpected',record FROM iteration_plans WHERE run_id=?`,
		"missing-child":            `DELETE FROM runs WHERE id=(SELECT json_extract(CAST(record AS TEXT),'$.child_id') FROM iteration_attempts WHERE run_id=? AND phase='result')`,
	}
	for name, mutation := range mutations {
		t.Run(name, func(t *testing.T) {
			_, store, _, boundary, _, run := terminalNestedHistoryFixture(t)
			db := terminalHistoryDB(t, store)
			if _, _, err := store.Load(t.Context(), run.ID); err != nil {
				t.Fatal("valid history refused before stimulus", err)
			}
			if _, err := db.ExecContext(t.Context(), mutation, run.ID); err != nil {
				t.Fatal(err)
			}
			before := terminalHistoryRows(t, db, run.ID)
			if _, _, err := store.Load(t.Context(), run.ID); err == nil {
				t.Fatal("mutated historical completion accepted")
			}
			if terminalHistoryRows(t, db, run.ID) != before || boundary.calls != 2 {
				t.Fatal("rejected read changed source state or ran effects")
			}
		})
	}
}
