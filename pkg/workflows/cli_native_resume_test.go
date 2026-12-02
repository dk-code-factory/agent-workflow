//go:build linux

package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"golang.org/x/sys/unix"
)

// Exercise the installed host dispatcher and stock CLI/controller. The local
// fake container API is the only substituted execution boundary.
func TestStockCLIResumeNativeInstalledHosts(t *testing.T) {
	// Establish that a detached stock daemon can be joined before starting one.
	probe, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		t.Fatalf("detached controller ownership requires pidfd: %v", err)
	}
	unix.Close(probe)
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
	t.Setenv("XDG_CACHE_HOME", filepath.Join(binDir, "cache"))
	for _, host := range []string{"codex", "claude"} {
		t.Run(host, func(t *testing.T) {
			e, _, docker := containerExecutor(t)
			if err := os.CopyFS(filepath.Join(binDir, "guardians"), os.DirFS(e.ContainerGuardianDirectory)); err != nil && host == "codex" {
				t.Fatal(err)
			}
			workspace := e.WorkspaceDir
			t.Cleanup(func() {
				_ = filepath.Walk(filepath.Join(workspace, ".agent-workflow/assets"), func(name string, info os.FileInfo, err error) error {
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
			const config = "agent-runtime: fixture\nagents:\n  fixture:\n    provider: codex-app-server\n    model: fixture-model\n    authentication: {mode: native}\n"
			put(workspace, "agents.yml", config)
			// The admitted configuration is explicitly selected from a nondefault
			// path. Recovery must use that same actual configuration when cold.
			configPath := filepath.Join(workspace, "runtime.yml")
			put(workspace, "runtime.yml", config)
			source := t.TempDir()
			put(source, "plugin.yaml", fmt.Sprintf("schema-version: 1\nname: resume-fixture\nversion: 1.0.0\nengine-version: %s\nhosts: [codex, claude]\nskills: [{name: check, path: skills/check/SKILL.md, workflow: workflows/main.yml, host-dispatcher: {protocol-version: 1, entrypoint: host/main.py}}]\n", buildinfo.Version))
			put(source, "skills/check/SKILL.md", "---\nname: check\ndescription: Check native resume\n---\nUse captured workflow.\n")
			put(source, "workflows/main.yml", `jobs:
  completed:
    container: {image: python:3.13-slim, files: [helper.py]}
    steps:
      - {id: once, argv: [printf, completed-once]}
      - id: helper
        argv: [python3, -B, /actions/helper.py]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object}
  continuation:
    needs: completed
    steps:
      - id: continue
        uses: input/wait
        with: {prompt: 'Continue?', evidence-id: fixture-gate}
`)
			put(source, "workflows/helper.py", nativeResumeCLIHelper)
			put(source, "host/main.py", nativeResumeCLIDispatcher)
			t.Setenv("AGENT_WORKFLOW_DISPATCH_PYTHON", python)
			runCLI := func(args ...string) ([]byte, error) {
				t.Helper()
				base := t.Context()
				if base.Err() != nil {
					base = context.Background()
				}
				ctx, cancel := context.WithTimeout(base, 20*time.Second)
				defer cancel()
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
			output := filepath.Join(t.TempDir(), "built")
			if out, err := runCLI("plugin", "build", "--target", host, "--output", output, source); err != nil {
				t.Fatalf("build package: %v %s", err, out)
			}
			root := filepath.Join(output, "resume-fixture/plugins/resume-fixture")
			var completed atomic.Int32
			docker.hostCommand = func(_ context.Context, args []string, _ []byte, _ string, _ []string) ([]byte, []byte, int, bool) {
				if len(args) == 2 && args[0] == "printf" && args[1] == "completed-once" {
					completed.Add(1)
					return []byte(args[1]), nil, 0, true
				}
				return nil, nil, 0, false
			}
			var controllerLog bytes.Buffer
			var done chan error
			var cancelController context.CancelFunc
			start := func(retained string) {
				t.Helper()
				args := []string{"controller", "--workspace", workspace, "--config", configPath}
				if retained != "" {
					args = append(args, "--admitted-run", retained)
				}
				controllerCtx, cancel := context.WithCancel(context.Background())
				cancelController = cancel
				cmd := exec.CommandContext(controllerCtx, binary, args...)
				cmd.Stdout, cmd.Stderr = &controllerLog, &controllerLog
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				done = make(chan error, 1)
				go func() { done <- cmd.Wait() }()
				deadline := time.Now().Add(10 * time.Second)
				for {
					address, err := os.ReadFile(filepath.Join(workspace, ".agent-workflow/controller.address"))
					if err == nil {
						transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
							return (&net.Dialer{}).DialContext(ctx, "unix", strings.TrimSpace(string(address)))
						}}
						client := &http.Client{Transport: transport, Timeout: time.Second}
						response, err := client.Get("http://controller/health")
						if err == nil {
							response.Body.Close()
						}
						transport.CloseIdleConnections()
						if err == nil && response.StatusCode == http.StatusOK {
							break
						}
					}
					select {
					case err := <-done:
						t.Fatalf("controller: %v %s", err, &controllerLog)
					default:
					}
					if time.Now().After(deadline) {
						t.Fatalf("controller readiness: %s", &controllerLog)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			stop := func() {
				t.Helper()
				if done == nil {
					return
				}
				if out, err := runCLI("stop", "--workspace", workspace); err != nil {
					t.Errorf("stop: %v %s", err, out)
				}
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("controller exit: %v %s", err, &controllerLog)
					}
				case <-time.After(5 * time.Second):
					cancelController()
					<-done
					t.Error("controller join deadline")
				}
				cancelController()
				done = nil
			}
			t.Cleanup(stop)
			start("")
			dispatch := func(operation string) ([]byte, error) {
				t.Helper()
				put(workspace, "request.json", `{}`)
				put(workspace, "phase.json", `{"operation":"`+operation+`"}`)
				return runCLI("plugin", "dispatch", "--plugin-root", root, "--workspace", workspace, "--request-id", "original", "--request-file", filepath.Join(workspace, "request.json"), "check")
			}
			if out, err := dispatch("inspect"); err != nil {
				t.Fatalf("inspect: %v %s", err, out)
			}
			out, err := dispatch("start")
			if err != nil {
				t.Fatalf("start: %v %s", err, out)
			}
			var projection DispatchProjection
			if err := json.Unmarshal(out, &projection); err != nil || projection.RunID == "" {
				t.Fatalf("projection: %v %s", err, out)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				out, err = dispatch("status")
				if err == nil && json.Unmarshal(out, &projection) == nil && projection.Status == RunStatusWaiting {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("waiting: %v %s", err, out)
				}
				time.Sleep(20 * time.Millisecond)
			}
			// A genuinely unconfigured native inspection stays forbidden.
			stateDir := filepath.Join(workspace, ".agent-workflow")
			inspection, err := OpenSQLiteInspection(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := inspection.Load(t.Context(), projection.RunID); !errors.Is(err, ErrNativePlanExecutionDisabled) || err.Error() != "native_plan_execution_disabled" {
				t.Fatal("unconfigured store accepted native run", err)
			}
			inspection.Close()
			// Healthy resume uses the controller's verification even if the CLI's
			// current config is unavailable. The unanswered gate keeps it waiting.
			if err := os.Remove(configPath); err != nil {
				t.Fatal(err)
			}
			if out, err := runCLI("resume", "--workspace", workspace, "--config", configPath, "--detach", projection.RunID); err != nil {
				t.Fatalf("healthy resume: %v %s", err, out)
			}
			stop()
			// Cold discovery must reject unavailable, malformed and incompatible
			// actual configs without launching an owner or changing its journal.
			db, err := sql.Open("sqlite", filepath.Join(stateDir, "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			checkpoint := func() string {
				t.Helper()
				var record, snapshot []byte
				var generation int64
				var owner string
				if err := db.QueryRow("SELECT record,snapshot,generation,owner FROM runs WHERE id=?", projection.RunID).Scan(&record, &snapshot, &generation, &owner); err != nil {
					t.Fatal(err)
				}
				var events, attempts int
				if err := db.QueryRow("SELECT (SELECT count(*) FROM events), (SELECT count(*) FROM attempts)").Scan(&events, &attempts); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("%s\n%s\n%d\n%s\n%d\n%d", record, snapshot, generation, owner, events, attempts)
			}
			before := checkpoint()
			for _, scenario := range []string{"missing", "invalid", "changed"} {
				if scenario == "invalid" {
					put(workspace, "runtime.yml", "invalid: [")
				}
				if scenario == "changed" {
					put(workspace, "runtime.yml", strings.Replace(config, "fixture-model", "different-model", 1))
				}
				if out, err := runCLI("resume", "--workspace", workspace, "--config", configPath, "--detach", projection.RunID); err == nil {
					t.Fatalf("%s config accepted: %s", scenario, out)
				}
				if checkpoint() != before {
					t.Fatalf("%s config mutated checkpoint", scenario)
				}
				if _, err := os.Stat(filepath.Join(stateDir, "controller.address")); !os.IsNotExist(err) {
					t.Fatalf("%s config started controller: %v", scenario, err)
				}
			}
			put(workspace, "runtime.yml", config)
			// Retained source bytes remain a prerequisite even when the selected
			// configuration is valid. Mutate only this disposable fixture tree.
			var snapshotBytes []byte
			if err := db.QueryRow("SELECT snapshot FROM runs WHERE id=?", projection.RunID).Scan(&snapshotBytes); err != nil {
				t.Fatal(err)
			}
			var snapshot Snapshot
			if err := json.Unmarshal(snapshotBytes, &snapshot); err != nil {
				t.Fatal(err)
			}
			bundle := snapshot.NativePlan.Source
			var asset string
			for _, entry := range bundle.Entries {
				if entry.Kind == "file" {
					asset = filepath.Join(stateDir, "assets", bundle.OriginID, bundle.ID, "files", filepath.FromSlash(entry.Path))
					break
				}
			}
			if asset == "" {
				t.Fatal("captured source file missing")
			}
			original, err := os.ReadFile(asset)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(asset)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Dir(asset), 0755); err != nil {
				t.Fatal(err)
			}
			for _, scenario := range []string{"missing", "altered"} {
				if scenario == "missing" {
					err = os.Remove(asset)
				} else {
					err = os.WriteFile(asset, append(bytes.Clone(original), '\n'), 0444)
				}
				if err != nil {
					t.Fatal(err)
				}
				if out, err := runCLI("resume", "--workspace", workspace, "--config", configPath, "--detach", projection.RunID); err == nil || !strings.Contains(err.Error(), "invalid_retained_native_plan") {
					t.Fatalf("%s asset accepted or failure replaced: %v %s", scenario, err, out)
				}
				if checkpoint() != before || completed.Load() != 1 {
					t.Fatalf("%s asset changed recovery history/effects", scenario)
				}
			}
			if err := os.Chmod(asset, 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(asset, original, info.Mode()); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(asset, info.Mode()); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Dir(asset), 0555); err != nil {
				t.Fatal(err)
			}
			// Verify cold retained configuration discovery in the stock controller,
			// then resume explicitly on the original root and completed effects.
			start(projection.RunID)
			out, err = dispatch("gates")
			if err != nil {
				t.Fatalf("gates: %v %s", err, out)
			}
			var gates DispatchGateProjection
			if err := json.Unmarshal(out, &gates); err != nil || len(gates.Gates) != 1 {
				t.Fatalf("gates: %v %s", err, out)
			}
			if out, err := runCLI("interrupt", "--workspace", workspace, projection.RunID); err != nil {
				t.Fatalf("interrupt: %v %s", err, out)
			}
			put(workspace, "answer.json", "true")
			if out, err := runCLI("answer", "--workspace", workspace, "--gate", gates.Gates[0].ID, "--evidence-id", "fixture-gate", "--answer-id", "approved", "--answer-file", filepath.Join(workspace, "answer.json"), projection.RunID); err != nil {
				t.Fatalf("answer: %v %s", err, out)
			}
			stop()
			// This invocation must perform the real cold CLI discovery and start
			// its stock recovery controller. Capture that exact daemon even when
			// resume returns an error, before making assertions about the result.
			out, err = runCLI("resume", "--workspace", workspace, "--config", configPath, projection.RunID)
			pidfd, daemonErr := nativeResumeDaemonPIDFD(stateDir, binary, workspace)
			if daemonErr != nil {
				t.Fatalf("own cold controller: %v (resume: %v %s)", daemonErr, err, out)
			}
			t.Cleanup(func() {
				defer unix.Close(pidfd)
				if out, err := runCLI("stop", "--workspace", workspace); err != nil {
					t.Errorf("stop cold controller: %v %s", err, out)
				}
				poll := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
				if n, err := unix.Poll(poll, 5000); err != nil || n != 1 {
					// The pidfd refers only to the peer whose exact stock binary,
					// workspace and command were checked below, without PID reuse.
					_ = unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0)
					_, _ = unix.Poll(poll, 5000)
					t.Errorf("cold controller join deadline: %v", err)
				}
			})
			if err != nil {
				t.Fatalf("stock resume: %v %s", err, out)
			}
			var run Run
			if err := json.Unmarshal(out, &run); err != nil || run.ID != projection.RunID || run.OriginID != projection.RunID || run.Status != RunStatusSucceeded || run.Generation <= 1 {
				t.Fatalf("recovery: %+v %v %s", run, err, out)
			}
			if completed.Load() != 1 {
				t.Fatalf("completed effect repeated %d times", completed.Load())
			}
			var count int
			if err := db.QueryRow("SELECT count(*) FROM runs").Scan(&count); err != nil || count != 1 {
				t.Fatalf("substituted root: %d %v", count, err)
			}
		})
	}
}

func nativeResumeDaemonPIDFD(dir, binary, workspace string) (int, error) {
	address, err := os.ReadFile(filepath.Join(dir, "controller.address"))
	if err != nil {
		return -1, err
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: strings.TrimSpace(string(address)), Net: "unix"})
	if err != nil {
		return -1, err
	}
	defer conn.Close()
	raw, err := conn.SyscallConn()
	if err != nil {
		return -1, err
	}
	var credential *unix.Ucred
	var credentialErr error
	if err := raw.Control(func(fd uintptr) {
		credential, credentialErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return -1, err
	}
	if credentialErr != nil {
		return -1, credentialErr
	}
	pid := int(credential.Pid)
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return -1, err
	}
	fail := func(err error) (int, error) { unix.Close(fd); return -1, err }
	executable, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return fail(err)
	}
	if executable != binary {
		return fail(fmt.Errorf("controller peer executable differs"))
	}
	args, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return fail(err)
	}
	parts := strings.Split(string(args), "\x00")
	if len(parts) < 5 || parts[0] != binary || parts[1] != "controller" || parts[2] != "--workspace" || parts[3] != workspace {
		return fail(fmt.Errorf("controller peer workspace/command differs"))
	}
	return fd, nil
}

const nativeResumeCLIDispatcher = `import json
from pathlib import Path
def dispatch(context,engine):
    workspace=Path(context['scope']['workspace'])
    operation=json.loads((workspace/'phase.json').read_text())['operation']
    identity=engine.package_identity(root=context['scope']['original_root'])
    intent={'intent':{'scope':context['scope'],'derived_root':context['scope']['original_root'],'derived_digest':identity['digest'],'inputs':{}}}
    expected_path=workspace/'plan.json'
    if operation=='inspect':
        pure=engine.inspect_workflow_pure_v1(workflow=intent)
        intent['expected_pure_identity']=pure['identity']
        bound=engine.inspect_workflow(workflow=intent)
        expected_path.write_text(json.dumps({'expected_identity':bound['identity'],'expected_pure_identity':pure['identity']}))
        return bound
    intent.update(json.loads(expected_path.read_text()))
    if operation=='start':return engine.start_workflow(workflow=intent)
    lookup=engine.lookup_workflow(workflow=intent)
    if not lookup['found']:raise RuntimeError('original admission missing')
    result=lookup['retained']
    if operation=='gates':return engine.read_workflow_gates(workflow=intent,run_id=result['run_id'])
    return result
`

const nativeResumeCLIHelper = `import json,sys
request=json.load(sys.stdin)
phase=request['phase']
response={'protocol':'action-v1','phase':phase}
if phase=='bindings':response.update(capabilities=['bindings','execute','validate_checkpoint','reconcile'],read_only_phases=['bindings','validate_checkpoint','reconcile'],bindings={})
elif phase=='execute':response['result']={'output':{}}
elif phase=='validate_checkpoint':response['valid']=True
elif phase=='reconcile':response.update(outcome='unknown',proof={})
print(json.dumps(response))
`
