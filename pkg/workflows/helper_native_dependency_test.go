package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

const nativeDependencyQuery = `{"operation":"get_current_native_dependency_v1"}`
const nativeDependencySource = `jobs:
  native:
    steps:
      - id: review
        uses: agent/run
        with:
          agent: reviewer.yaml
          prompt: Inspect
          model: captured
          turns: 3
          input: {exact: 9007199254740993}
          output: {schema: {type: object}, repair-attempts: 0}
  accept:
    container:
      files: [helpers/]
    needs: [native]
    steps:
      - id: accept
        argv: [python3, /actions/helpers/action.py]
        protocol: action-v1
        effect: read_only
        input-schema: {type: object}
        output-schema: {type: object}
        input: {}
`

type nativeDependencyBoundary struct {
	boundCommandBoundary
	executor *Executor
	inspect  func(context.Context, *taskStateService, ActionContext) error
	calls    int
}

func (b *nativeDependencyBoundary) RunContainerAction(ctx context.Context, request ContainerActionRequest) (ContainerActionResponse, error) {
	valid := true
	out := ContainerActionResponse{Protocol: ContainerActionV1, Phase: request.Phase, Capabilities: []string{"bindings", "execute", "validate_checkpoint", "reconcile"}, ReadOnlyPhases: []string{"bindings", "validate_checkpoint", "reconcile"}, Bindings: json.RawMessage(`{}`), Valid: &valid}
	if request.Phase == "execute" {
		service, err := b.executor.newTaskStateService(ctx)
		if err != nil || service == nil {
			return out, fmt.Errorf("actual helper service unavailable: %v", err)
		}
		defer service.close()
		b.calls++
		if err := b.inspect(ctx, service, request.Context); err != nil {
			return out, err
		}
		out.Result = ActionValue{Output: json.RawMessage(`{"checked":true}`)}
	}
	if request.Phase == "reconcile" {
		out.Outcome = "unknown"
	}
	return out, nil
}

// The scripted provider supplies its own version, exactly as a real runner's
// SessionResult does; this fixture is not live provider qualification.
type nativeDependencyRunner struct{ *nativeTaskFixture }

func (f *nativeDependencyRunner) RunTurn(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
	result, err := f.nativeTaskFixture.RunTurn(ctx, req, emit)
	result.ProviderVersion = "codex_cli_rs/0.172.0 (fixture)"
	return result, err
}

// These fixtures execute the actual admitted interpreter, journal and durable
// WorkerManager. Only the low-level provider SessionRunner is SCRIPTED.
func nativeDependencyFixture(t *testing.T, source string, inspect func(context.Context, *taskStateService, ActionContext) error) (*Executor, *SQLiteStore, *envelopeExecutionEngine, *nativeDependencyBoundary, RunRequest) {
	t.Helper()
	e, store, engine, _, req := envelopeBoundFixture(t, source, "")
	e.Workers.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return &nativeDependencyRunner{engine.target}, nil, nil, nil
	}
	engine.target.respond = func(request SessionRequest) (map[string]any, error) {
		session := request.SessionID
		if session == "" {
			session = "session-" + request.ParentWorkerID
		}
		return map[string]any{"structured": map[string]any{"original": true}, "provider_model_observation": map[string]any{"version": 1, "provider": "codex-app-server", "scope": "thread_configuration", "source": "thread/start.model", "provider_version": "codex_cli_rs/0.172.0 (fixture)", "model": "observed-not-requested", "session_id": session, "turn_id": "original-turn"}}, nil
	}
	entries := []AssetInput{}
	paths := []string{}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/helpers/action.py", Mode: 0644, Data: []byte("# scripted helper boundary; never executed\n")}})
	})
	for _, source := range req.NativePlan.Capture.Record().Sources {
		entries = append(entries, source.Input)
		paths = append(paths, source.Input.Path)
	}
	bundle, _, _, err := describeAssetSource(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	provenance := DispatchProvenance{Version: 1, RequestID: "native-dependency-request", Purpose: "workflow", RequestDigest: strings.Repeat("1", 64), WorkspaceDigest: strings.Repeat("2", 64), SourceDigest: strings.Repeat("3", 64), HostDigest: strings.Repeat("4", 64), Skill: "review"}
	binding := PackageBinding{Version: 1, Name: "native-dependency-fixture", PackageVersion: "1.0.0", EngineVersion: "1.0.0", Skill: "review", Workflow: req.Ref, Digest: bundle.ID, Dispatch: &provenance}
	req.Package = &PackageSource{Binding: binding, Entries: entries}
	recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
		record.Selection.Envelope.Package = &NativePlanPackage{Binding: binding, Paths: paths}
		record.Selection.Envelope.RequestID = provenance.RequestID
	})
	boundary := &nativeDependencyBoundary{executor: e, inspect: inspect}
	e.Boundary = boundary
	return e, store, engine, boundary, req
}

func nativeDependencyRPC(ctx context.Context, s *taskStateService, token, body string) (int, []byte, error) {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", s.dir+"/rpc.sock")
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/v1", strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := transport.RoundTrip(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, raw, err
}

func TestHelperNativeDependencyOriginalDispatch(t *testing.T) {
	var evidence map[string]any
	e, store, engine, boundary, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		d, revoke, err := s.capability(ctx, "execute", ac)
		if err != nil {
			return err
		}
		defer revoke()
		code, raw, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("expected associated original native result: HTTP %d %s %v", code, raw, err)
		}
		if err = json.Unmarshal(raw, &evidence); err != nil {
			return err
		}
		if evidence["kind"] != "helper-native-dependency-v1" || evidence["execution_authority"] != "none" || evidence["coordinate"] != "workflows/main.yml/jobs/native/steps/review" {
			return fmt.Errorf("wrong closed association: %s", raw)
		}
		observation, ok := evidence["provider_model_observation"].(map[string]any)
		if !ok || observation["model"] != "observed-not-requested" || observation["session_id"] != nil || len(fmt.Sprint(observation["session_fingerprint"])) != 64 {
			return fmt.Errorf("missing original scoped observation: %s", raw)
		}
		if strings.Contains(string(raw), "session-agent_") || strings.Contains(string(raw), "\"original\"") || strings.Contains(string(raw), "Inspect") {
			return fmt.Errorf("private result leaked: %s", raw)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run, err := e.Run(ctx, req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded {
		t.Fatalf("actual original execution: %v %v", run, err)
	}
	attempts, err := store.Attempts(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var selected *Attempt
	for i := range attempts {
		if attempts[i].JobID == "native" {
			selected = &attempts[i]
		}
	}
	if selected == nil || evidence["attempt_id"] != selected.ID || evidence["agent"] != selected.AgentTask.Reference || boundary.calls != 1 || len(engine.target.requests) != 1 {
		t.Fatal("not original durable dispatch", evidence, attempts, boundary.calls)
	}
	if _, err = store.DispatchSessionResult(t.Context(), run.ID, run.NativePlanSHA, *req.Package.Binding.Dispatch); err == nil {
		t.Fatal("ordinary enclosing workflow session result guard widened")
	}
}
