package clirunner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestNativeExecutionActualPendingControlValidatesKnownSiblings(t *testing.T) {
	requireRecordedBoundEngine(t)
	for _, turns := range []string{"4.5", "0", "2147483648", "4.0"} {
		t.Run(turns, func(t *testing.T) {
			request := nativePlanFixture()
			request.InputsClassification = "nonsecret"
			request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
			replacePlanSource(&request, request.Workflow, func(string) string {
				return "on: {workflow_call: {inputs: {turns: {type: number, default: " + turns + "}}}}\njobs: {review: {steps: [{id: previous, run: fixture-command, shell: sh}, {id: native, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect, model: '${{ steps.previous.outputs.model }}', turns: '${{ inputs.turns }}'}}]}}\n"
			})
			for range 3 {
				report := InspectPlan(t.Context(), request)
				if turns == "4.0" {
					if !report.Bound || !report.Pending || report.Admitted || report.Identity == "" {
						t.Fatal("legitimate dynamic workflow rejected", report)
					}
					if _, err := BindNativePlan(t.Context(), request, report.Identity); err != nil {
						t.Fatal(err)
					}
				} else {
					if report.Bound || report.Admitted || report.Identity != "" {
						t.Fatal("pending model concealed invalid known turns", report)
					}
					if _, err := BindNativePlan(t.Context(), request, strings.Repeat("a", 64)); err == nil {
						t.Fatal("invalid known turns bound")
					}
				}
			}
		})
	}
}

func TestNativeExecutionActualContainerDefaultIdentitySurvivesRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("deterministic container metadata executable uses a POSIX shell")
	}
	bin := t.TempDir()
	probe := filepath.Join(bin, "probes")
	t.Setenv("CAPTURE_CONTAINER_PROBE", probe)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\n[ \"$1\" = image ] && [ \"$2\" = inspect ] || exit 99\nprintf 'probe\\n' >> \"$CAPTURE_CONTAINER_PROBE\"\nprintf '%s\\n' '[{\"Config\":{\"Labels\":{\"agent-workflow.guardian-protocol\":\"" + runtimeexec.GuardianProtocol + "\"}}}]'\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, identity := range []string{"", "uid: 1234, ", "gid: 2345, ", "uid: 1234, gid: 2345, "} {
		for _, mode := range []string{"run", "prepare"} {
			t.Run(mode+"/"+identity, func(t *testing.T) {
				if err := os.Remove(probe); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				e, store, engine, boundary, bound := actualEffectSourceFixture(t, "jobs: {work: {steps: [{id: command, run: fixture-command, shell: sh}]}}", 128, func(request *PlanAdmissionRequest) {
					replacePlanSource(request, request.Config, func(s string) string {
						return "execution: {mode: container, image: fixture-image@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, " + identity + "runtime: docker}\n" + s
					})
				})
				if _, err := os.Stat(probe); !os.IsNotExist(err) {
					t.Fatal("pure capture/inspection probed runtime", err)
				}
				var run *workflows.Run
				var err error
				if mode == "run" {
					run, err = e.Run(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
				} else {
					run, err = e.Prepare(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
				}
				if err != nil || run == nil {
					t.Fatal("unchanged authored container rejected", run, err)
				}
				_, before, err := store.Load(t.Context(), run.ID)
				if err != nil || before.Execution.UID == nil || before.Execution.GID == nil {
					t.Fatal("effective identity not retained", before.Execution, err)
				}
				pinned, err := runtimeexec.PinPolicy(t.Context(), e.CommandExecution)
				if err != nil || !workflows.JSONValuesEqual(pinned, before.Execution) {
					t.Fatal("retained identity differs from ordinary pinning", before.Execution, pinned, err)
				}
				for _, field := range []string{"uid", "gid"} {
					changed := before
					value := *before.Execution.UID + 1
					if field == "uid" {
						changed.Execution.UID = &value
					} else {
						value = *before.Execution.GID + 1
						changed.Execution.GID = &value
					}
					stageActualEnvelopeWitness(t, store, *run, &changed)
					if engine.Runner.VerifyNativePlan(t.Context(), bound.Capture, bound.Engine, *run, changed) == nil {
						t.Fatal("different effective identity accepted", field)
					}
				}
				for _, retry := range []bool{false, true} {
					done, err := e.Resume(t.Context(), run.ID, nil, retry)
					if err != nil || done.Status != workflows.RunStatusSucceeded || boundary.calls != 1 {
						t.Fatal("unchanged container recovery failed or replayed", done, err, boundary.calls)
					}
					_, after, err := store.Load(t.Context(), run.ID)
					if err != nil || !workflows.JSONValuesEqual(before.NativePlan, after.NativePlan) || !workflows.JSONValuesEqual(before.Execution, after.Execution) {
						t.Fatal("recovery changed retained identity", err)
					}
				}
			})
		}
	}
}

type nativeDispatchMeasurements struct {
	bytes  []uint64
	calls  atomic.Int32
	change string
}

// Actual admission, source verification and role restoration remain Runner
// methods. Only provider availability and the final session turn are fixtures.
type measuredNativeDispatchRunner struct {
	*Runner
	measure *nativeDispatchMeasurements
}

func (r *measuredNativeDispatchRunner) Preflight(ctx context.Context, _ []string) error {
	return ctx.Err()
}
func (r *measuredNativeDispatchRunner) RunnerForRoles(raw json.RawMessage) (workflows.AgentRunner, error) {
	actual, err := r.Runner.RunnerForRoles(raw)
	if err != nil {
		return nil, err
	}
	return &measuredNativeDispatchRunner{Runner: actual.(*Runner), measure: r.measure}, nil
}
func (r *measuredNativeDispatchRunner) AdmitNativePlanOccurrence(ctx context.Context, source *workflows.NativePlanCapture, raw json.RawMessage, request workflows.AgentRequest) (workflows.AgentRequest, error) {
	if r.measure.change != "" {
		role := r.Config.Agents[r.Config.NativeRole()]
		switch r.measure.change {
		case "model":
			role.Model = "changed-model"
		case "tools":
			role.Tools = []string{"Read"}
		case "workspace":
			r.Workspace += "-changed"
		case "runtime":
			r.Config.AgentRuntime = "writer"
		case "grants":
			role.MCPGrants = []workflows.ToolGrant{{Server: "foreign", Tool: "foreign"}}
		case "between":
			if len(r.measure.bytes) == 1 {
				role.Tools = []string{"Read"}
			}
		}
		r.Config.Agents[r.Config.NativeRole()] = role
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	admitted, err := r.Runner.AdmitNativePlanOccurrence(ctx, source, raw, request)
	runtime.ReadMemStats(&after)
	r.measure.bytes = append(r.measure.bytes, after.TotalAlloc-before.TotalAlloc)
	return admitted, err
}

type deterministicNativeSession struct {
	*Runner
	measure *nativeDispatchMeasurements
}

func (s *deterministicNativeSession) WithWorkerWorkspace(role, workspace string) (workflows.SessionRunner, error) {
	actual, err := s.Runner.WithWorkerWorkspace(role, workspace)
	if err != nil {
		return nil, err
	}
	return &deterministicNativeSession{Runner: actual.(*Runner), measure: s.measure}, nil
}

func (*deterministicNativeSession) Capabilities(string) (workflows.ProviderCapabilities, error) {
	return workflows.ProviderCapabilities{Sessions: true, Resume: true, Interrupt: true}, nil
}
func (s *deterministicNativeSession) RunTurn(_ context.Context, request workflows.SessionRequest, _ func(workflows.ProviderEvent)) (workflows.SessionResult, error) {
	call := s.measure.calls.Add(1)
	return workflows.SessionResult{SessionID: fmt.Sprintf("fixture-session-%d", call), Status: workflows.RunStatusSucceeded, Outputs: map[string]any{"text": "done"}}, nil
}

func TestNativeExecutionActualNativeDispatchAvoidsResourceCopies(t *testing.T) {
	for _, change := range []string{"", "model", "tools", "workspace", "runtime", "grants", "between"} {
		t.Run("change="+change, func(t *testing.T) {
			source := "jobs: {work: {steps: [{id: first, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect}}, {id: second, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect}}, {id: third, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect}}]}}"
			sourceBytes := 128
			if change == "" {
				sourceBytes = 4 << 20
			}
			e, store, engine, _, bound := actualEffectSourceFixture(t, source, sourceBytes, func(request *PlanAdmissionRequest) {
				replacePlanSource(request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
				// The native-only graph is admitted rather than command-pending.
				request.Envelope.BoundaryIdentity = "actual-effect-fixture-v1"
			})
			if err := os.MkdirAll(e.WorkspaceDir, 0700); err != nil {
				t.Fatal(err)
			}
			measure := &nativeDispatchMeasurements{change: change}
			e.Agents = &measuredNativeDispatchRunner{Runner: engine.Runner, measure: measure}
			slots := make(chan struct{}, 4)
			workers := &workflows.WorkerManager{Store: store, Slots: slots, Factory: func(context.Context, string, string, []string) (workflows.SessionRunner, []string, map[string]string, error) {
				return &deterministicNativeSession{Runner: engine.Runner, measure: measure}, []string{}, nil, nil
			}}
			if err := workers.Init(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); workers.Serve(ctx) }()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("native fixture workers did not stop")
				}
			})
			e.Workers, e.Slots, e.BeforeFinalize = workers, slots, workers.StopRun
			run, err := e.Run(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
			if change != "" {
				calls, gates := int32(0), 1
				if change == "between" {
					calls, gates = 1, 2
				}
				if err == nil || run == nil || measure.calls.Load() != calls || len(measure.bytes) != gates {
					t.Fatal("changed imminent controls reached worker", run, err, measure)
				}
				return
			}
			if err != nil || run == nil || run.Status != workflows.RunStatusSucceeded || measure.calls.Load() != 3 || len(measure.bytes) != 3 {
				t.Fatal("actual native dispatch failed", run, err, measure)
			}
			for _, allocated := range measure.bytes {
				// Original dispatch recaptured >=10 complete 4 MiB buffers. This
				// generous bound allows one buffer, but config/role work needs none.
				if allocated >= 4<<20 {
					t.Fatal("native dispatch copied captured resource", allocated)
				}
			}
			t.Logf("actual native dispatch with 4 MiB resource: per-dispatch imminent controls allocated %v bytes", measure.bytes)
			if _, err := e.Resume(t.Context(), run.ID, nil, true); err != nil || measure.calls.Load() != 3 {
				t.Fatal("completed native retry replayed", err, measure.calls.Load())
			}
		})
	}
}
