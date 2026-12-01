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

// Preserve the actual Runner's initial and retained verification methods while
// observing setup entrypoints. A rejection must not reach any of these methods.
type actualInitialAdmissionProbe struct {
	*Runner
	pins, discoveries, preflights, factories int
}

func (r *actualInitialAdmissionProbe) PinRoles(context.Context) (json.RawMessage, error) {
	r.pins++
	return nil, fmt.Errorf("forbidden pinning")
}
func (r *actualInitialAdmissionProbe) DiscoverRoles(context.Context) (json.RawMessage, error) {
	r.discoveries++
	return nil, fmt.Errorf("forbidden discovery")
}
func (r *actualInitialAdmissionProbe) Preflight(context.Context, []string) error {
	r.preflights++
	return fmt.Errorf("forbidden runtime probe")
}
func (r *actualInitialAdmissionProbe) RunnerForRoles(json.RawMessage) (workflows.AgentRunner, error) {
	r.factories++
	return nil, fmt.Errorf("forbidden role factory")
}

type actualInitialBoundary struct {
	identity    string
	pins, calls int
}

func (b *actualInitialBoundary) NativePlanBoundaryIdentity() string { return b.identity }
func (b *actualInitialBoundary) CheckPolicy(runtimeexec.Policy) error {
	b.pins++
	return fmt.Errorf("forbidden boundary setup")
}
func (b *actualInitialBoundary) CheckDefinitions(map[string]*workflows.Workflow) error {
	b.pins++
	return fmt.Errorf("forbidden boundary admission")
}
func (b *actualInitialBoundary) RunCommand(context.Context, workflows.CommandRequest) (map[string]any, error) {
	b.calls++
	return nil, fmt.Errorf("forbidden command dispatch")
}

func TestNativeExecutionActualInitialEnvelopeAdmissionRejectsBeforeSetup(t *testing.T) {
	requireRecordedBoundEngine(t)
	for _, mode := range []string{"run", "prepare"} {
		for _, change := range []string{"identity", "installed-config", "installed-boundary"} {
			t.Run(mode+"/"+change, func(t *testing.T) {
				request := nativePlanFixture()
				request.InputsClassification = "nonsecret"
				request.Envelope = &workflows.NativePlanEnvelope{Version: 1, BoundaryIdentity: "actual-boundary"}
				request.Workspace = filepath.Join(t.TempDir(), "absent")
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
				probe := &actualInitialAdmissionProbe{Runner: runner}
				boundary := &actualInitialBoundary{identity: "actual-boundary"}
				store, err := workflows.OpenSQLite(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				e := &workflows.Executor{Store: store, Agents: probe, Boundary: boundary, Workers: &workflows.WorkerManager{}, WorkspaceDir: request.Workspace, MaxParallel: 4}
				if change == "identity" {
					bound.ExpectedIdentity = strings.Repeat("0", 64)
				} else {
					installed := *e
					if change == "installed-config" {
						foreign, err := NativePlanRunner(t.Context(), bound)
						if err != nil {
							t.Fatal(err)
						}
						role := foreign.Config.Agents[foreign.Config.NativeRole()]
						role.Model = "foreign-model"
						foreign.Config.Agents[foreign.Config.NativeRole()] = role
						installed.Agents = foreign
					} else {
						installed.Boundary = &actualInitialBoundary{identity: "foreign-boundary"}
					}
					if err := installed.ConfigureNativePlanVerification(); err != nil {
						t.Fatal(err)
					}
				}
				req := workflows.RunRequest{Ref: bound.Entry, NativePlan: bound}
				var run *workflows.Run
				if mode == "run" {
					run, err = e.Run(t.Context(), req)
				} else {
					run, err = e.Prepare(t.Context(), req)
				}
				if err == nil || run != nil || probe.pins != 0 || probe.discoveries != 0 || probe.preflights != 0 || probe.factories != 0 || boundary.pins != 0 || boundary.calls != 0 {
					t.Fatal("actual engine identity/store policy rejection reached setup", run, err, probe, boundary)
				}
				page, err := store.List(t.Context())
				if err != nil || len(page) != 0 {
					t.Fatal("rejection persisted an admission", page, err)
				}
				if entries, err := os.ReadDir(filepath.Join(store.Dir, "assets")); err != nil && !os.IsNotExist(err) || len(entries) != 0 {
					t.Fatal("rejection staged retained assets", entries, err)
				}
				if _, err := os.Lstat(request.Workspace); !os.IsNotExist(err) {
					t.Fatal("rejection consulted or created effect workspace", err)
				}
			})
		}
	}
}

func TestNativeExecutionActualInitialGateCannotReplaceRetainedWitness(t *testing.T) {
	family := actualEnvelopeFamilyFixture(t, 1, 1024)
	member := family.members[0]
	if err := family.runner.VerifyNativePlanAdmission(t.Context(), family.bound.Capture, family.bound.Engine, member.run, member.snap); err == nil {
		t.Fatal("retained bundles accepted as a fresh admission")
	}
	binding := *member.snap.NativePlan
	member.snap.NativePlan = &binding
	binding.Source, binding.Record, binding.Occurrence = nil, nil, nil
	if err := family.runner.VerifyNativePlanAdmission(t.Context(), family.bound.Capture, family.bound.Engine, member.run, member.snap); err != nil {
		t.Fatal("pure initial engine comparison required staged physical evidence", err)
	}
	if err := family.runner.VerifyNativePlan(t.Context(), family.bound.Capture, family.bound.Engine, member.run, member.snap); err == nil {
		t.Fatal("initial comparison bypassed retained witness requirement")
	}
}

func TestNativeExecutionActualPendingChecklistRejectsInspectAndBind(t *testing.T) {
	requireRecordedBoundEngine(t)
	request := nativePlanFixture()
	request.InputsClassification = "nonsecret"
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
	replacePlanSource(&request, request.Workflow, func(string) string {
		return "jobs: {review: {steps: [{id: previous, run: fixture-command, shell: sh}, {id: native, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect, model: '${{ steps.previous.outputs.model }}', checklist: {max-retries: 1, stages: [{argv: [echo, verify]}]}}}]}}\n"
	})
	report := InspectPlan(t.Context(), request)
	if report.Bound || report.Admitted || report.Identity != "" {
		t.Fatal("pending model admitted unsupported checklist", report)
	}
	if bound, err := BindNativePlan(t.Context(), request, strings.Repeat("a", 64)); err == nil || bound != nil {
		t.Fatal("unsupported checklist bound", bound, err)
	}
}
