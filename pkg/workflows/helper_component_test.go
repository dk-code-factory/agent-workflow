package workflows

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const helperComponentQuery = `{"operation":"inspect_component_controls_v1","component":{"workflow":"workflows/main.yml","job":"work","step":1,"inputs_classification":"nonsecret","inputs":{"count":9007199254740993}}}`

// Transport tests isolate the actual-engine interface. Actual clirunner source,
// definition, control and scoped-identity checks live in plan_component_test.go.
type helperComponentTestEngine struct {
	NativePlanEngine
	AgentRunner
	calls int
	read  func(context.Context, *NativePlanCapture, json.RawMessage, HelperComponentSelection) error
}

func (e *helperComponentTestEngine) InspectNativePlanComponentControls(ctx context.Context, capture *NativePlanCapture, record json.RawMessage, selected HelperComponentSelection) (*NativeComponentControls, error) {
	e.calls++
	if e.read != nil {
		if err := e.read(ctx, capture, record, selected); err != nil {
			return nil, err
		}
	}
	return &NativeComponentControls{Status: "unsupported", Reason: "transport_test_no_controls"}, nil
}

func helperComponentEndpoint(t *testing.T) (*taskStateService, *SQLiteStore, *Run, context.Context, ActionContext, *helperComponentTestEngine) {
	t.Helper()
	s, store, run, ctx, ac := currentRunFixture(t)
	engine := &helperComponentTestEngine{AgentRunner: s.executor.Agents, NativePlanEngine: s.executor.Agents.(NativePlanEngine)}
	s.executor.Agents = engine
	return s, store, run, ctx, ac, engine
}

func TestHelperComponentAuthenticatedReadOnlyPhases(t *testing.T) {
	s, store, run, ctx, ac, engine := helperComponentEndpoint(t)
	engine.read = func(ctx context.Context, capture *NativePlanCapture, record json.RawMessage, selected HelperComponentSelection) error {
		if capture == nil || len(record) == 0 || string(capture.files["workflows/main.yml"]) == "" ||
			selected.Inputs["count"] != json.Number("9007199254740993") {
			t.Fatal("engine did not receive owned retained sources and exact inputs", selected)
		}
		return nil
	}
	var before int
	if err := store.db.QueryRow("SELECT count(*) FROM events").Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
		d, revoke, err := s.capability(ctx, phase, ac)
		if err != nil {
			t.Fatal(err)
		}
		code, raw := taskStateRPC(t, s, d.Token, helperComponentQuery)
		var got HelperComponentEvidence
		if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Version != 1 || got.Kind != "helper-component-controls-v1" || got.ExecutionAuthority != "none" || got.TaskPayload != "not_validated" ||
			got.CurrentRun.RootRunID != run.ID || got.CurrentRun.Phase != phase || got.Coordinate != "workflows/main.yml/jobs/work/steps/1" || len(got.ComponentSHA256) != 64 || len(got.InputsDigest) != 64 || got.Controls.Status != "unsupported" {
			t.Fatalf("%s component: %d %s", phase, code, raw)
		}
		if strings.Contains(string(raw), "9007199254740993") || strings.Contains(string(raw), d.Token) {
			t.Fatal("component leaked query values or capability", string(raw))
		}
		revoke()
		if code, _ := taskStateRPC(t, s, d.Token, helperComponentQuery); code != http.StatusUnauthorized {
			t.Fatal("revoked query accepted", code)
		}
	}
	var after, groups int
	if err := store.db.QueryRow("SELECT count(*) FROM events").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow("SELECT count(*) FROM task_groups").Scan(&groups); err != nil {
		t.Fatal(err)
	}
	if before != after || groups != 0 || engine.calls != 4 {
		t.Fatal("component read mutated state", before, after, groups, engine.calls)
	}
}

func TestHelperComponentRejectsUntrustedSchemaAndClassification(t *testing.T) {
	s, _, _, ctx, ac, engine := helperComponentEndpoint(t)
	d, revoke, err := s.capability(ctx, "execute", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	for _, body := range []string{
		strings.Replace(helperComponentQuery, `"component":`, `"run_id":"copied","component":`, 1),
		strings.Replace(helperComponentQuery, `"workflow":`, `"scope":{},"workflow":`, 1),
		strings.Replace(helperComponentQuery, `"workflow":`, `"native_role":"copied","workflow":`, 1),
		strings.Replace(helperComponentQuery, `"workflow":`, `"sources":[],"workflow":`, 1),
		strings.Replace(helperComponentQuery, `"workflow":`, `"scoped":{"identity":"copied"},"workflow":`, 1),
		strings.Replace(helperComponentQuery, `"workflow":`, `"Workflow":`, 1),
		strings.Replace(helperComponentQuery, `"step":1`, `"step":1,"step":1`, 1),
		strings.Replace(helperComponentQuery, `"nonsecret"`, `"secret"`, 1),
		strings.Replace(helperComponentQuery, `"step":1`, `"step":0`, 1),
		strings.Replace(helperComponentQuery, `"count":9007199254740993`, `"count":"ghp_abcdefghijklmnop12345678"`, 1),
		strings.Replace(helperComponentQuery, `"count":9007199254740993`, `"count":"`+strings.Repeat("x", 1<<20)+`"`, 1),
		helperComponentQuery + `{}`,
	} {
		if code, _ := taskStateRPC(t, s, d.Token, body); code != http.StatusBadRequest {
			t.Fatalf("untrusted component accepted: %d %.160s", code, body)
		}
	}
	if engine.calls != 0 {
		t.Fatal("invalid data reached inspector", engine.calls)
	}
}

func TestHelperComponentRechecksOwnershipAfterInspection(t *testing.T) {
	for _, change := range []string{"stale", "cancel", "finalizing", "admission"} {
		t.Run(change, func(t *testing.T) {
			s, store, run, ctx, ac, engine := helperComponentEndpoint(t)
			d, revoke, err := s.capability(ctx, "execute", ac)
			if err != nil {
				t.Fatal(err)
			}
			defer revoke()
			engine.read = func(context.Context, *NativePlanCapture, json.RawMessage, HelperComponentSelection) error {
				var err error
				switch change {
				case "stale":
					_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID)
				case "cancel":
					_, err = store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", run.ID)
				case "finalizing":
					_, err = store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", run.ID)
				case "admission":
					_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", "original-request")
				}
				return err
			}
			if code, raw := taskStateRPC(t, s, d.Token, helperComponentQuery); code != http.StatusConflict {
				t.Fatalf("ownership changed during inspection: %d %s", code, raw)
			}
			if engine.calls != 1 {
				t.Fatal("post-inspection check was not exercised", engine.calls)
			}
		})
	}
}

func TestHelperComponentRejectsChangedRetainedAdmissionBeforeInspection(t *testing.T) {
	for _, change := range []string{"stale", "package", "assets", "admission", "missing-action", "no-inspector"} {
		t.Run(change, func(t *testing.T) {
			s, store, run, ctx, ac, engine := helperComponentEndpoint(t)
			actions := []ActionContext{ac}
			if change == "missing-action" {
				actions = nil
			}
			d, revoke, err := s.capability(ctx, "execute", actions...)
			if err != nil {
				t.Fatal(err)
			}
			defer revoke()
			switch change {
			case "stale":
				_, err = store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", run.ID)
			case "admission":
				_, err = store.db.Exec("DELETE FROM admission_requests WHERE request_id=?", "original-request")
			case "no-inspector":
				s.executor.Agents = engine.AgentRunner
			case "package", "assets":
				_, snap, loadErr := store.Load(t.Context(), run.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				if change == "package" {
					snap.Package.Digest = strings.Repeat("f", 64)
					raw, _ := json.Marshal(snap)
					_, err = store.db.Exec("UPDATE runs SET snapshot=? WHERE id=?", raw, run.ID)
				} else {
					root, pathErr := store.AssetBundlePath(snap.Package.Assets)
					if pathErr != nil {
						t.Fatal(pathErr)
					}
					file := filepath.Join(root, "workflows", "reviewer.yaml")
					if err = os.Chmod(file, 0600); err == nil {
						err = os.WriteFile(file, []byte("substituted source"), 0600)
					}
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if code, raw := taskStateRPC(t, s, d.Token, helperComponentQuery); code != http.StatusConflict {
				t.Fatalf("changed admission accepted: %d %s", code, raw)
			}
			if engine.calls != 0 {
				t.Fatal("unverified admission reached engine", engine.calls)
			}
		})
	}
}

func TestHelperComponentRecoveryKeepsOriginalActionAndCurrentOwner(t *testing.T) {
	s, store, run, ctx, ac, _ := helperComponentEndpoint(t)
	run.Status = RunStatusInterrupted
	if err := store.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	resumed, err := store.QueueResume(t.Context(), run.ID, "component-recovery", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Status = RunStatusRunning
	if err := store.Claim(t.Context(), resumed, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	d, revoke, err := s.capability(fenceContext(t.Context(), resumed), "reconcile", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	code, raw := taskStateRPC(t, s, d.Token, helperComponentQuery)
	var got HelperComponentEvidence
	if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.CurrentRun.RootRunID != run.ID || got.CurrentRun.OriginalAction.Generation != ac.Generation || got.CurrentRun.RuntimeOwner.Generation <= ac.Generation {
		t.Fatalf("same-root recovery binding: %d %s", code, raw)
	}
}

func TestHelperComponentActionProcessUsesAuthenticatedSocket(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	s, _, run, ctx, ac, engine := helperComponentEndpoint(t)
	d, revoke, err := s.capability(ctx, "execute", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	// The process runs on the host in this deterministic transport test, so use
	// the real socket path in place of the production container mount spelling.
	d.Socket = filepath.Join(s.dir, "rpc.sock")
	f := ctx.Value(fenceKey{}).(executionFence)
	raw, err := encodeContainerRequest(f, ac, "execute", json.RawMessage(helperComponentQuery), nil, ActionValue{}, d)
	if err != nil {
		t.Fatal(err)
	}
	output, err := runHelperComponentProcess(t.Context(), python, raw, 5*time.Second)
	if err != nil {
		t.Fatalf("real helper process: %s %v", output, err)
	}
	response, err := decodeContainerResponse(output, "execute")
	var value struct {
		Evidence HelperComponentEvidence `json:"evidence"`
	}
	if err != nil || json.Unmarshal(response.Result.Output, &value) != nil || value.Evidence.CurrentRun.RootRunID != run.ID || engine.calls != 1 {
		t.Fatalf("helper-process evidence: %s %v", output, err)
	}
}

func runHelperComponentProcess(ctx context.Context, python string, raw []byte, socketTimeout time.Duration) ([]byte, error) {
	// Bound both the process and inherited-pipe cleanup independently of the
	// Python client's transport deadline. Neither inherits the suite timeout.
	process, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(process, python, "-c", `
import http.client, json, socket, sys
request = json.load(sys.stdin)
assert request["protocol"] == "action-v1" and request["phase"] == "execute"
endpoint = request["task_state"]
connection = http.client.HTTPConnection("localhost", timeout=float(sys.argv[1]))
connection.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
# HTTPConnection's timeout does not configure a manually supplied socket.
connection.sock.settimeout(float(sys.argv[1]))
connection.sock.connect(endpoint["socket"])
connection.request("POST", "/v1", json.dumps(request["input"]), {"Authorization":"Bearer " + endpoint["token"]})
response = connection.getresponse()
assert response.status == 200, response.read()
evidence = json.loads(response.read())
print(json.dumps({"protocol":"action-v1","phase":"execute","result":{"output":{"evidence":evidence}}}))
`, strconv.FormatFloat(socketTimeout.Seconds(), 'f', -1, 64))
	command.WaitDelay = time.Second
	command.Stdin = strings.NewReader(string(raw))
	return command.CombinedOutput()
}

func TestHelperComponentActionProcessBoundsStalledResponse(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	s, _, _, ctx, ac, engine := helperComponentEndpoint(t)
	hook, cancel := context.WithCancel(ctx)
	defer cancel()
	d, revoke, err := s.capability(hook, "execute", ac)
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	finished := make(chan struct{})
	engine.read = func(ctx context.Context, _ *NativePlanCapture, _ json.RawMessage, _ HelperComponentSelection) error {
		defer close(finished)
		<-ctx.Done()
		return ctx.Err()
	}
	d.Socket = filepath.Join(s.dir, "rpc.sock")
	f := ctx.Value(fenceKey{}).(executionFence)
	raw, err := encodeContainerRequest(f, ac, "execute", json.RawMessage(helperComponentQuery), nil, ActionValue{}, d)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	output, err := runHelperComponentProcess(t.Context(), python, raw, 200*time.Millisecond)
	elapsed := time.Since(started)
	// Join the endpoint even if the HTTP server has not noticed the closed
	// client yet. Capability cleanup must never await this deliberately stalled
	// inspector without canceling its hook first.
	cancel()
	if err == nil || !strings.Contains(string(output), "TimeoutError") || elapsed >= 5*time.Second {
		t.Fatalf("stalled response did not hit the socket deadline: elapsed=%s error=%v output=%s", elapsed, err, output)
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled inspector did not finish after hook cancellation")
	}
	t.Logf("stalled socket timed out and inspector joined in %s", time.Since(started))
}
