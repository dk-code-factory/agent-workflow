package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
)

// This fixture builds and runs the stock CLI/controller. Only the container API
// is scripted; there is no consumer Go Store/Boundary/Factory integration.
func TestHelperCurrentRunStockInstalledCLI(t *testing.T) {
	const cliTimeout = 30 * time.Second
	const observationTimeout = 15 * time.Second
	const cleanupTimeout = 5 * time.Second
	// Start, observing the actual helper, and original lookup share one
	// publication window. The helper consumes this same absolute deadline.
	const reservationWindow = cliTimeout + observationTimeout + cliTimeout
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	binary := filepath.Join(binDir, "agent-workflow")
	identity := "github.com/dk-code-factory/agent-workflow/internal/buildinfo."
	flags := "-X " + identity + "Commit=" + strings.Repeat("a", 40) + " -X " + identity + "SourceFingerprint=" + strings.Repeat("b", 64) + " -X " + identity + "Dirty=false"
	build := exec.CommandContext(t.Context(), "go", "build", "-ldflags", flags, "-o", binary, "./cmd/agent-workflow")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("stock build: %v\n%s", err, out)
	}
	for _, host := range []string{"codex", "claude"} {
		t.Run(host, func(t *testing.T) {
			e, _, docker := containerExecutor(t)
			// The normal fake command's 15s limit must not preempt a valid
			// publication window. This remains inside the real 5m hook bound.
			docker.commandTimeout = reservationWindow + cleanupTimeout
			// Guardian bytes remain the ordinary deterministic fake-runtime fixture.
			if err := os.CopyFS(filepath.Join(binDir, "guardians"), os.DirFS(e.ContainerGuardianDirectory)); err != nil && host == "codex" {
				t.Fatal(err)
			}
			workspace := e.WorkspaceDir
			t.Cleanup(func() {
				_ = filepath.Walk(filepath.Join(workspace, ".agent-workflow", "assets"), func(name string, info os.FileInfo, err error) error {
					if err == nil && info.IsDir() {
						return os.Chmod(name, 0700)
					}
					return err
				})
			})
			put := func(root, name, contents string) {
				t.Helper()
				p := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(contents), 0644); err != nil {
					t.Fatal(err)
				}
			}
			put(workspace, "agents.yml", "agent-runtime: fixture\nagents:\n  fixture:\n    provider: codex-app-server\n    model: fixture-model\n    authentication: {mode: native}\n")
			source := t.TempDir()
			put(source, "plugin.yaml", fmt.Sprintf("schema-version: 1\nname: current-run\nversion: 1.0.0\nengine-version: %s\nhosts: [codex, claude]\nskills: [{name: check, path: skills/check/SKILL.md, workflow: workflows/main.yml, host-dispatcher: {protocol-version: 1, entrypoint: host/main.py}}]\n", buildinfo.Version))
			put(source, "skills/check/SKILL.md", "---\nname: check\ndescription: Check deterministic identity\n---\nUse captured workflow.\n")
			put(source, "workflows/main.yml", `on: {workflow_call: {inputs: {count: {type: number, required: true}}}}
jobs:
  check:
    container:
      image: python:3.13-slim
      files: [helper.py, client.py]
    steps:
      - id: sibling
        argv: [printf, completed-sibling]
      - id: helper
        argv: [python3, -B, /actions/helper.py]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object, properties: {value: {type: string}}, required: [value]}
  continuation:
    needs: check
    steps:
      - id: continue
        uses: input/wait
        with:
          prompt: Continue deterministic fixture?
          evidence-id: fixture-gate
`)

			client, err := os.ReadFile("../../examples/task-state/workflows/client.py")
			if err != nil {
				t.Fatal(err)
			}
			put(source, "workflows/client.py", string(client))
			put(source, "workflows/helper.py", currentRunCLIHelper)
			put(source, "host/main.py", currentRunCLIDispatcher)
			t.Setenv("AGENT_WORKFLOW_DISPATCH_PYTHON", python)
			invokeCLI := func(ctx context.Context, args ...string) ([]byte, error) {
				t.Helper()
				cmd := exec.CommandContext(ctx, binary, args...)
				cmd.Dir = workspace
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err != nil {
					return out, fmt.Errorf("%w: %s", err, &stderr)
				}
				return out, nil
			}
			runCLI := func(args ...string) ([]byte, error) {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), cliTimeout)
				defer cancel()
				return invokeCLI(ctx, args...)
			}
			output := filepath.Join(t.TempDir(), "built")
			if out, err := runCLI("plugin", "build", "--target", host, "--output", output, source); err != nil {
				t.Fatalf("build package: %v\n%s", err, out)
			}
			root := filepath.Join(output, "current-run", "plugins", "current-run")
			var sibling atomic.Int32
			docker.hostCommand = func(_ context.Context, args []string, _ []byte, _ string, _ []string) ([]byte, []byte, int, bool) {
				if len(args) == 2 && args[0] == "printf" && args[1] == "completed-sibling" {
					sibling.Add(1)
					return []byte(args[1]), nil, 0, true
				}
				return nil, nil, 0, false
			}
			// Explicitly own the stock controller handle. Dispatch will use its ordinary
			// health/typed start path without leaving a detached test process behind.
			controllerCtx, stop := context.WithCancel(t.Context())
			controller := exec.CommandContext(controllerCtx, binary, "controller", "--workspace", workspace, "--config", filepath.Join(workspace, "agents.yml"), "--parallel", "4")
			var controllerLog bytes.Buffer
			controller.Stdout = &controllerLog
			controller.Stderr = &controllerLog
			if err := controller.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var controllerErr error
			go func() { controllerErr = controller.Wait(); close(done) }()
			t.Cleanup(func() {
				_, _ = runCLI("stop", "--workspace", workspace)
				stop()
				select {
				case <-done:
				case <-time.After(cleanupTimeout):
					t.Error("stock controller did not join")
				}
				if t.Failed() {
					t.Log("controller log:", controllerLog.String())
				}
			})
			await := func(name string, ready func() bool) {
				t.Helper()
				deadline := time.Now().Add(observationTimeout)
				for time.Now().Before(deadline) {
					if ready() {
						return
					}
					select {
					case <-done:
						t.Fatalf("controller exited: %v %s", controllerErr, &controllerLog)
					default:
					}
					time.Sleep(20 * time.Millisecond)
				}
				t.Fatalf("timed out waiting for %s", name)
			}
			await("controller readiness", func() bool { _, err := runCLI("list", "--workspace", workspace); return err == nil })
			var reservationDeadline time.Time
			dispatch := func(operation, requestID string) ([]byte, error) {
				t.Helper()
				put(workspace, "request.json", `{}`)
				put(workspace, "phase.json", `{"operation":"`+operation+`"}`)
				args := []string{"plugin", "dispatch", "--plugin-root", root, "--workspace", workspace, "--request-id", requestID, "--request-file", filepath.Join(workspace, "request.json"), "check"}
				if operation == "lookup" {
					// A delayed lookup cannot outlive the helper's shared
					// deadline even when the individual CLI budget remains.
					ctx, cancel := context.WithTimeout(t.Context(), cliTimeout)
					defer cancel()
					ctx, finish := context.WithDeadline(ctx, reservationDeadline)
					defer finish()
					return invokeCLI(ctx, args...)
				}
				return runCLI(args...)
			}
			if out, err := dispatch("inspect", "original"); err != nil {
				t.Fatalf("inspect %v %s", err, out)
			}
			reservationDeadline = time.Now().Add(reservationWindow)
			put(workspace, "reservation-deadline.json", fmt.Sprintf(`{"unix_nano":%d}`, reservationDeadline.UnixNano()))
			if out, err := dispatch("lost-start", "original"); err == nil || !strings.Contains(err.Error(), "scripted original start acknowledgement lost") {
				t.Fatalf("expected scripted lost acknowledgement, got %v: %s", err, out)
			}
			await("identity before acknowledgement", func() bool { _, err := os.Stat(filepath.Join(workspace, "observed.json")); return err == nil })
			if _, err := os.Stat(filepath.Join(workspace, "consumer-writes")); !os.IsNotExist(err) {
				t.Fatal("consumer wrote before original root recovered", err)
			}
			out, err := dispatch("lookup", "original")
			if err != nil {
				t.Fatalf("original lookup %v %s", err, out)
			}
			var projection DispatchProjection
			if err := json.Unmarshal(out, &projection); err != nil {
				t.Fatal(err, string(out))
			}
			await("consumer completion", func() bool { _, err := os.Stat(filepath.Join(workspace, "consumer-writes")); return err == nil })
			await("waiting workflow", func() bool {
				out, err := dispatch("status", "original")
				var status DispatchProjection
				return err == nil && json.Unmarshal(out, &status) == nil && status.Status == RunStatusWaiting
			})
			observed, err := os.ReadFile(filepath.Join(workspace, "observed.json"))
			if err != nil {
				t.Fatal(err)
			}
			var first HelperCurrentRun
			if json.Unmarshal(observed, &first) != nil || first.RootRunID != projection.RunID || first.NativePlanIdentity == "" {
				t.Fatal("missing actual stock helper binding", string(observed))
			}
			// Resume through the stock external-input continuation path. Its
			// admitted new generation validates the old helper checkpoint.
			gateRaw, err := dispatch("gates", "original")
			if err != nil {
				t.Fatal(err, string(gateRaw))
			}
			var gates DispatchGateProjection
			if err := json.Unmarshal(gateRaw, &gates); err != nil || len(gates.Gates) != 1 {
				t.Fatal("missing captured gate", err, string(gateRaw))
			}
			put(workspace, "answer.json", "true")
			if out, err := runCLI("answer", "--workspace", workspace, "--gate", gates.Gates[0].ID, "--evidence-id", "fixture-gate", "--answer-id", "fixture-answer", "--answer-file", filepath.Join(workspace, "answer.json"), projection.RunID); err != nil {
				t.Fatalf("stock continuation: %v %s", err, out)
			}
			await("validation generation", func() bool {
				raw, err := os.ReadFile(filepath.Join(workspace, "validation.json"))
				if err != nil {
					return false
				}
				var got HelperCurrentRun
				return json.Unmarshal(raw, &got) == nil && got.RootRunID == first.RootRunID && got.OriginalAction == first.OriginalAction && got.RuntimeOwner.Generation > first.RuntimeOwner.Generation
			})
			await("successful recovered workflow", func() bool {
				out, err := dispatch("status", "original")
				var status DispatchProjection
				return err == nil && json.Unmarshal(out, &status) == nil && status.Status == RunStatusSucceeded
			})
			receipt, err := os.ReadFile(filepath.Join(workspace, "consumer-writes"))
			if err != nil || string(receipt) != "one" || sibling.Load() != 1 {
				t.Fatal("resume altered completed work", string(receipt), sibling.Load(), err)
			}
			// A fresh root with matching application labels uses its own authentic
			// capability and fails the old private reservation before another write.
			if out, err := dispatch("inspect-foreign", "foreign"); err != nil {
				t.Fatalf("foreign inspect %v %s", err, out)
			}
			if out, err := dispatch("start-foreign", "foreign"); err != nil {
				t.Fatalf("foreign start %v %s", err, out)
			}
			await("foreign hold", func() bool { _, err := os.Stat(filepath.Join(workspace, "foreign-held")); return err == nil })
			await("foreign failure", func() bool {
				out, err := dispatch("status-foreign", "foreign")
				var status DispatchProjection
				return err == nil && json.Unmarshal(out, &status) == nil && (status.Status == RunStatusFailed || status.Status == RunStatusNeedsAttention)
			})
			receipt, _ = os.ReadFile(filepath.Join(workspace, "consumer-writes"))
			if string(receipt) != "one" {
				t.Fatal("foreign root borrowed reservation")
			}
		})
	}
}

const currentRunCLIDispatcher = `import json
from pathlib import Path
def dispatch(context,engine):
    workspace=Path(context['scope']['workspace'])
    operation=json.loads((workspace/'phase.json').read_text())['operation']
    foreign='foreign' in operation
    identity=engine.package_identity(root=context['scope']['original_root'])
    intent={'intent':{'scope':context['scope'],'derived_root':context['scope']['original_root'],'derived_digest':identity['digest'],'inputs':{'count':9007199254740993}}}
    expected_path=workspace/('foreign-plan.json' if foreign else 'plan.json')
    if operation.startswith('inspect'):
        pure=engine.inspect_workflow_pure_v1(workflow=intent)
        intent['expected_pure_identity']=pure['identity']
        bound=engine.inspect_workflow(workflow=intent)
        expected={'expected_identity':bound['identity'],'expected_pure_identity':pure['identity']}
        expected_path.write_text(json.dumps(expected))
        return bound
    intent.update(json.loads(expected_path.read_text()))
    if operation in ('lost-start','start-foreign'):
        result=engine.start_workflow(workflow=intent)
        if operation=='lost-start':raise RuntimeError('scripted original start acknowledgement lost')
        return result
    lookup=engine.lookup_workflow(workflow=intent)
    if not lookup['found']:raise RuntimeError('original admission remains missing')
    result=lookup['retained']
    if operation=='gates':return engine.read_workflow_gates(workflow=intent,run_id=result['run_id'])
    if operation=='lookup':
        expected=json.loads(expected_path.read_text())
        expected.update(result)
        (workspace/'reservation.json').write_text(json.dumps(expected))
    return result
`

const currentRunCLIHelper = `import json,time
from pathlib import Path
import sys
from client import TaskState
request=json.load(sys.stdin)
identity=TaskState(request).call('get_current_run')
copied=dict(request)
copied['context']={'run_id':'copied-unrelated-root','generation':999}
copied['runtime_owner']={'run_id':'copied-unrelated-root','generation':999}
if TaskState(copied).call('get_current_run')!=identity:raise RuntimeError('JSON labels changed authenticated identity')
workspace=Path.cwd()
phase=request['phase']
if identity['version']!=1 or identity['phase']!=phase:raise RuntimeError('current hook phase differs')
action=identity['original_action']
if (action['workflow'],action['job_id'],action['step_id'])!=('workflows/main.yml','check','helper'):raise RuntimeError('current action mapping differs')
if phase=='bindings':(workspace/'observed.json').write_text(json.dumps(identity))
deadline=json.loads((workspace/'reservation-deadline.json').read_text())['unix_nano']
while True:
    try:reservation=json.loads((workspace/'reservation.json').read_text());break
    except (FileNotFoundError,json.JSONDecodeError):
        remaining=(deadline-time.time_ns())/1_000_000_000
        if remaining<=0:raise RuntimeError('original reservation remains unavailable') from None
        time.sleep(min(.02,remaining))
if (identity['root_run_id']!=reservation['run_id'] or identity['native_plan_identity']!=reservation['expected_identity'] or identity['package']!=reservation['package'] or identity['provenance']!=reservation['provenance']):
    (workspace/'foreign-held').write_text('held before consumer writes')
    raise RuntimeError('current invocation differs from original reservation')
response={'protocol':'action-v1','phase':phase}
if phase=='bindings':response.update(capabilities=['bindings','execute','validate_checkpoint','reconcile'],read_only_phases=['bindings','validate_checkpoint','reconcile'],bindings={'root':identity['root_run_id']})
elif phase=='execute':
    receipt=workspace/'consumer-writes'
    if receipt.exists():raise RuntimeError('completed consumer write repeated')
    receipt.write_text('one')
    response['result']={'output':{'value':'ready'}}
elif phase=='validate_checkpoint':
    (workspace/'validation.json').write_text(json.dumps(identity))
    response['valid']=True
elif phase=='reconcile':response.update(outcome='unknown',proof={'held':True})
print(json.dumps(response))
`
