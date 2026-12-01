package clirunner

import (
	"context"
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
	calls int
	deny  bool
	after func(int) error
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
