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
	executor          *Executor
	inspect           func(context.Context, *taskStateService, ActionContext) error
	calls             int
	reconcileNoEffect bool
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
		if b.reconcileNoEffect {
			out.Outcome = "no_effect"
			out.Proof = json.RawMessage(`{"scripted_read_only_no_effect":true}`)
		}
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
func nativeDependencyFixture(t *testing.T, source string, inspect func(context.Context, *taskStateService, ActionContext) error, definitions ...string) (*Executor, *SQLiteStore, *envelopeExecutionEngine, *nativeDependencyBoundary, RunRequest) {
	t.Helper()
	return nativeDependencyFixtureOwned(t, source, inspect, nil, definitions...)
}

func nativeDependencyFixtureOwned(t *testing.T, source string, inspect func(context.Context, *taskStateService, ActionContext) error, owner func(context.CancelFunc, <-chan struct{}), definitions ...string) (*Executor, *SQLiteStore, *envelopeExecutionEngine, *nativeDependencyBoundary, RunRequest) {
	t.Helper()
	owners := []func(context.CancelFunc, <-chan struct{}){}
	if owner != nil {
		owners = append(owners, owner)
	}
	e, store, engine, _, req := envelopeBoundFixture(t, source, "", owners...)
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
		if len(definitions) == 1 {
			for i := range record.Sources {
				if record.Sources[i].Input.Path == "workflows/reviewer.yaml" {
					record.Sources[i].Input.Data = []byte(definitions[0])
				}
			}
		}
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

// This test-only engine keeps actual source/envelope verification, but its
// low-level occurrence admission does not impose envelopeBoundFixture's single
// hard-coded model/turn tuple. It is not a provider conformance implementation.
type nativeDependencyOccurrenceEngine struct{ *envelopeExecutionEngine }

func (e *nativeDependencyOccurrenceEngine) AdmitNativePlanOccurrence(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, request AgentRequest) (AgentRequest, error) {
	_, _, _, err := e.boundExecutionEngine.NativePlanControls(ctx, c, raw)
	return request, err
}

func TestHelperNativeDependencyDistinctAndAbsent(t *testing.T) {
	for _, model := range []string{"explicit-one", "explicit-two", ""} {
		t.Run("model-"+model, func(t *testing.T) {
			source := strings.Replace(nativeDependencySource, "model: captured", "model: "+model, 1)
			effort := ""
			if model == "explicit-one" {
				effort = "low"
			}
			if model == "explicit-two" {
				effort = "medium"
			}
			definition := "name: reviewer\ndescription: Review\ninstructions: Inspect captured assignment\n"
			if effort != "" {
				definition += "reasoning-effort: " + effort + "\n"
			}
			if model == "" {
				source = strings.Replace(source, "          model: \n", "", 1)
			}
			e, _, engine, _, req := nativeDependencyFixture(t, source, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				var first string
				for _, phase := range []string{"bindings", "execute", "validate_checkpoint", "reconcile"} {
					d, revoke, err := s.capability(ctx, phase, ac)
					if err != nil {
						return err
					}
					code, raw, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery)
					revoke()
					if err != nil || code != 200 {
						return fmt.Errorf("phase %s: %d %s %v", phase, code, raw, err)
					}
					var proof HelperNativeDependencyEvidence
					if err = json.Unmarshal(raw, &proof); err != nil {
						return err
					}
					want := model
					if want == "" {
						want = "fixture-model"
					}
					if proof.Delivery.Model != want || proof.Delivery.Effort != effort || proof.Delivery.Turns != 3 || proof.Effort != nil || proof.ProviderModelObservation != nil {
						return fmt.Errorf("configuration became observation: %s", raw)
					}
					if first != "" && first != proof.InvocationID {
						return fmt.Errorf("re-read created another invocation")
					}
					first = proof.InvocationID
					if code, _, err = nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery); err != nil || code != 401 {
						return fmt.Errorf("revoked read: %d %v", code, err)
					}
				}
				return nil
			}, definition)
			e.Agents = &nativeDependencyOccurrenceEngine{engine}
			engine.target.respond = func(SessionRequest) (map[string]any, error) {
				return map[string]any{"structured": map[string]any{"original": true}}, nil
			}
			run, err := e.Run(t.Context(), req)
			if err != nil || run.Status != RunStatusSucceeded || len(engine.target.requests) != 1 {
				t.Fatal(run, err)
			}
		})
	}
}

func TestHelperNativeDependencySchemaAssociationsAndNoEffects(t *testing.T) {
	e, _, engine, _, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		d, revoke, err := s.capability(ctx, "execute", ac)
		if err != nil {
			return err
		}
		defer revoke()
		counts := func() string {
			var v []int
			for _, table := range []string{"events", "task_groups", "attempts", "workers", "messages", "action_attempts"} {
				var count int
				if err := s.store.db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil {
					t.Fatal(err)
				}
				v = append(v, count)
			}
			return fmt.Sprint(v)
		}
		before := counts()
		for _, body := range []string{`{"operation":"get_current_native_dependency_v1","run_id":"foreign"}`, `{"operation":"get_current_native_dependency_v1","component":{}}`, `{"operation":"get_current_native_dependency_v1","operation":"get_current_native_dependency_v1"}`, `{"Operation":"get_current_native_dependency_v1"}`, nativeDependencyQuery + `{}`} {
			code, raw, err := nativeDependencyRPC(ctx, s, d.Token, body)
			if err != nil || code != 400 {
				return fmt.Errorf("untrusted selector: %d %s %v", code, raw, err)
			}
		}
		attempts, err := s.store.Attempts(ctx, ac.RunID)
		if err != nil {
			return err
		}
		var selected Attempt
		for _, a := range attempts {
			if a.JobID == "native" {
				selected = a
			}
		}
		manager := &WorkerManager{Store: s.store}
		worker, err := manager.Get(ctx, ac.RunID, selected.AgentTask.Reference)
		if err != nil {
			return err
		}
		messages, err := manager.Messages(ctx, ac.RunID, worker.ID)
		if err != nil || len(messages) != 1 {
			return fmt.Errorf("original messages: %v", err)
		}
		message := messages[0]
		originalRun, _, err := s.store.Load(ctx, ac.RunID)
		if err != nil {
			return err
		}
		originalRunRaw, _ := json.Marshal(originalRun)
		// Only negative mutations below touch SQL. Every positive row was produced
		// by the original Executor/WorkerManager, and every injury is restored.
		write := func(table, id string, value any) error {
			raw, err := json.Marshal(value)
			if run, ok := value.(*Run); ok {
				raw, err = marshalRunRecord(run)
			}
			if run, ok := value.(Run); ok {
				raw, err = marshalRunRecord(&run)
			}
			if err != nil {
				return err
			}
			_, err = s.store.db.Exec("UPDATE "+table+" SET record=? WHERE id=?", raw, id)
			return err
		}
		for _, injury := range []string{"reference", "operation", "attempt", "message-worker", "message-attempt", "message-structured", "observation-role", "session", "definition", "skill", "workspace", "role", "repair", "unrequested-effort", "observation-extra", "observation-model-type", "observation-session", "observation-version", "observation-provider-version", "observation-too-large", "job-output-only", "committed-attempt", "iteration", "no-completed-step", "current-action"} {
			copyAttempt := selected
			copyDispatch := *selected.AgentTask
			copyAttempt.AgentTask = &copyDispatch
			copyWorker := worker
			copyMessage := message
			copyResult := message.Result
			copyResult.Outputs = cloneJSONMap(message.Result.Outputs)
			copyMessage.Result = copyResult
			observation := cloneJSONMap(message.Result.Outputs["provider_model_observation"].(map[string]any))
			copyMessage.Result.Outputs["provider_model_observation"] = observation
			action := ac
			switch injury {
			case "reference":
				copyDispatch.Reference = "agent_foreign"
			case "operation":
				copyDispatch.Operation = "foreign-operation"
			case "attempt":
				copyAttempt.RunID = "foreign-run"
			case "message-structured":
				copyMessage.Result.Outputs["structured"] = map[string]any{"foreign": true}
			case "observation-role":
				observation["provider"] = "claude-sdk"
				observation["scope"] = "last_parent_response"
				observation["source"] = "sdk.assistant.message.model"
				observation["provider_version"] = "claude-agent-sdk@0.3.334"
				delete(observation, "turn_id")
				observation["response_id"] = "foreign-response"
				copyMessage.Result.ProviderVersion = "claude-agent-sdk@0.3.334"
			case "message-worker":
				copyMessage.WorkerID = "agent_foreign"
			case "message-attempt":
				copyMessage.TaskAttemptID = "foreign-attempt"
			case "session":
				copyMessage.Result.SessionID = "foreign-session"
			case "definition":
				definition := *worker.Definition
				definition.Bytes += "\n# substituted"
				copyWorker.Definition = &definition
			case "skill":
				copyWorker.Skill = &SkillInvocation{ID: "foreign-skill"}
			case "workspace":
				copyWorker.TaskWorkspace = "/foreign"
			case "role":
				copyWorker.Role = "claude"
			case "repair":
				copyMessage.RepairOnly = true
			case "unrequested-effort":
				copyMessage.Result.TaskEffort = &NativeTaskEffortEvidence{Applied: "high"}
			case "observation-extra":
				observation["accepted"] = true
			case "observation-model-type":
				observation["model"] = true
			case "observation-session":
				observation["session_id"] = "foreign-session"
			case "observation-version":
				observation["version"] = 2
			case "observation-provider-version":
				observation["provider_version"] = "foreign-version"
			case "observation-too-large":
				observation["model"] = strings.Repeat("x", 2049)
			case "current-action":
				action.JobID = "native"
			default:
				var changed Run
				if err := json.Unmarshal(originalRunRaw, &changed); err != nil {
					return err
				}
				job := changed.Jobs["native"]
				switch injury {
				case "job-output-only":
					job.Steps = nil
					job.Outputs = map[string]any{"structured": map[string]any{"original": true}}
				case "committed-attempt":
					step := job.Steps["review"]
					step.AttemptID = "uncommitted"
					job.Steps["review"] = step
				case "iteration":
					job.Iterations[0].Number = 2
				case "no-completed-step":
					step := job.Steps["review"]
					step.Status = RunStatusSkipped
					job.Steps["review"] = step
					job.Iterations[0].Steps = job.Steps
				}
				changed.Owner = originalRun.Owner
				changed.Jobs["native"] = job
				if err := write("runs", changed.ID, changed); err != nil {
					return err
				}
			}
			if err := write("attempts", selected.ID, copyAttempt); err != nil {
				return err
			}
			if err := write("workers", worker.ID, copyWorker); err != nil {
				return err
			}
			if err := write("messages", message.ID, copyMessage); err != nil {
				return err
			}
			token := d.Token
			var undo func()
			if injury == "current-action" {
				other, close, err := s.capability(ctx, "execute", action)
				if err != nil {
					return err
				}
				token = other.Token
				undo = close
			}
			code, raw, readErr := nativeDependencyRPC(ctx, s, token, nativeDependencyQuery)
			if undo != nil {
				undo()
			}
			for _, restore := range []struct {
				table, id string
				value     any
			}{{"runs", originalRun.ID, originalRun}, {"attempts", selected.ID, selected}, {"workers", worker.ID, worker}, {"messages", message.ID, message}} {
				if err := write(restore.table, restore.id, restore.value); err != nil {
					return err
				}
			}
			if code2, raw2, err2 := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery); err2 != nil || code2 != 200 {
				return fmt.Errorf("restoration after %s: %d %s %v", injury, code2, raw2, err2)
			}
			if readErr != nil || code != 409 {
				return fmt.Errorf("injury %s accepted: %d %s %v", injury, code, raw, readErr)
			}
		}
		if before != counts() {
			return fmt.Errorf("reader created effects: %s -> %s", before, counts())
		}
		return nil
	})
	run, err := e.Run(t.Context(), req)
	if err != nil || run == nil || run.Status != RunStatusSucceeded || len(engine.target.requests) != 1 {
		t.Fatal(run, err)
	}
}

func TestHelperNativeDependencyCurrentOwnership(t *testing.T) {
	for _, injury := range []string{"no-action", "stale", "cancel", "finalizing", "admission", "native-plan"} {
		t.Run(injury, func(t *testing.T) {
			e, _, engine, _, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				args := []ActionContext{ac}
				if injury == "no-action" {
					args = nil
				}
				d, revoke, err := s.capability(ctx, "reconcile", args...)
				if err != nil {
					return err
				}
				defer revoke()
				var restore func() error
				switch injury {
				case "stale":
					_, err = s.store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", ac.RunID)
					restore = func() error {
						_, err := s.store.db.Exec("UPDATE runs SET generation=generation-1 WHERE id=?", ac.RunID)
						return err
					}
				case "cancel":
					_, err = s.store.db.Exec("INSERT INTO cancellations(run_id,requested_at) VALUES(?,0)", ac.RunID)
					restore = func() error {
						_, err := s.store.db.Exec("DELETE FROM cancellations WHERE run_id=?", ac.RunID)
						return err
					}
				case "finalizing":
					_, err = s.store.db.Exec("UPDATE executions SET finalizing=1 WHERE run_id=?", ac.RunID)
					restore = func() error {
						_, err := s.store.db.Exec("UPDATE executions SET finalizing=0 WHERE run_id=?", ac.RunID)
						return err
					}
				case "admission":
					_, err = s.store.db.Exec("UPDATE admission_requests SET request_id='foreign' WHERE run_id=?", ac.RunID)
					restore = func() error {
						_, err := s.store.db.Exec("UPDATE admission_requests SET request_id='native-dependency-request' WHERE run_id=?", ac.RunID)
						return err
					}
				case "native-plan":
					engine := s.executor.Agents.(*envelopeExecutionEngine)
					engine.denied = true
					restore = func() error { engine.denied = false; return nil }
				}
				if err != nil {
					return err
				}
				code, raw, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery)
				if restore != nil {
					if restoreErr := restore(); restoreErr != nil {
						return restoreErr
					}
				}
				if err != nil || code != 409 {
					return fmt.Errorf("owner %s accepted: %d %s %v", injury, code, raw, err)
				}
				return nil
			})
			run, err := e.Run(t.Context(), req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded || len(engine.target.requests) != 1 {
				t.Fatal(run, err)
			}
		})
	}
}

func TestHelperNativeDependencyCapturedSelection(t *testing.T) {
	for _, variant := range []string{"absent", "multiple", "skipped", "repeat"} {
		t.Run(variant, func(t *testing.T) {
			source := nativeDependencySource
			want := 409
			calls := 1
			switch variant {
			case "absent":
				source = strings.Replace(source, "needs: [native]", "needs: []", 1)
			case "multiple":
				block := strings.Split(strings.Split(source, "  native:\n")[1], "  accept:")[0]
				source = strings.Replace(source, "  accept:", "  other:\n"+block+"  accept:", 1)
				source = strings.Replace(source, "needs: [native]", "needs: [native, other]", 1)
				calls = 2
			case "skipped":
				source = strings.Replace(source, "  native:\n", "  native:\n    if: 'false'\n", 1)
				source = strings.Replace(source, "    needs: [native]", "    needs: [native]\n    if: 'true'", 1)
				calls = 0
			case "repeat":
				source = strings.Replace(source, "  native:\n", "  native:\n    repeat: {max-attempts: 2, until: '${{ iteration.number == 2 }}'}\n", 1)
				want = 200
				calls = 2
			}
			e, _, engine, _, req := nativeDependencyFixture(t, source, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				d, revoke, err := s.capability(ctx, "execute", ac)
				if err != nil {
					return err
				}
				defer revoke()
				code, raw, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery)
				if err != nil || code != want {
					return fmt.Errorf("selection %s: %d %s %v", variant, code, raw, err)
				}
				if want == 200 {
					var proof HelperNativeDependencyEvidence
					if err = json.Unmarshal(raw, &proof); err != nil {
						return err
					}
					run, _, err := s.store.Load(ctx, ac.RunID)
					if err != nil {
						return err
					}
					last := run.Jobs["native"].Iterations[1]
					if proof.AttemptID != last.Steps["review"].AttemptID {
						return fmt.Errorf("repeat selected another original attempt")
					}
				}
				return nil
			})
			run, err := e.Run(t.Context(), req)
			if err != nil || run == nil || run.Status != RunStatusSucceeded || len(engine.target.requests) != calls {
				t.Fatal(run, err, len(engine.target.requests), calls)
			}
		})
	}
}

type nativeDependencyReadEngine struct {
	*envelopeExecutionEngine
	afterVerify func() error
}

func (e *nativeDependencyReadEngine) VerifyNativePlan(ctx context.Context, c *NativePlanCapture, raw json.RawMessage, run Run, snap Snapshot) error {
	if err := e.envelopeExecutionEngine.VerifyNativePlan(ctx, c, raw, run, snap); err != nil {
		return err
	}
	if e.afterVerify != nil {
		return e.afterVerify()
	}
	return nil
}

func TestHelperNativeDependencyFinalFenceAndRecovery(t *testing.T) {
	var verifier *nativeDependencyReadEngine
	var originalInvocation string
	reads := 0
	e, store, engine, boundary, req := nativeDependencyFixture(t, nativeDependencySource, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
		d, revoke, err := s.capability(ctx, "execute", ac)
		if err != nil {
			return err
		}
		defer revoke()
		// Count the actual verification chain once, then change ownership from its
		// final verifier callback. This exercises the independent final fence without
		// a production test hook, clock race, callback API or cached authority.
		count := 0
		verifier.afterVerify = func() error { count++; return nil }
		code, raw, err := nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery)
		verifier.afterVerify = nil
		if err != nil || code != 200 || count < 2 {
			return fmt.Errorf("baseline final-fence read: %d %s %v (%d)", code, raw, err, count)
		}
		var proof HelperNativeDependencyEvidence
		if err = json.Unmarshal(raw, &proof); err != nil {
			return err
		}
		if originalInvocation != "" && proof.InvocationID != originalInvocation {
			return fmt.Errorf("recovery replaced original native message")
		}
		originalInvocation = proof.InvocationID
		calls := 0
		changed := false
		verifier.afterVerify = func() error {
			calls++
			if calls == count {
				changed = true
				_, err := s.store.db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", ac.RunID)
				return err
			}
			return nil
		}
		code, raw, err = nativeDependencyRPC(ctx, s, d.Token, nativeDependencyQuery)
		verifier.afterVerify = nil
		if changed {
			if _, restoreErr := s.store.db.Exec("UPDATE runs SET generation=generation-1 WHERE id=?", ac.RunID); restoreErr != nil {
				return restoreErr
			}
		}
		if !changed || err != nil || code != 409 {
			return fmt.Errorf("final fence did not refuse: changed=%t %d %s %v", changed, code, raw, err)
		}
		reads++
		if reads == 1 {
			return fmt.Errorf("SCRIPTED lost read-only helper completion after original native result")
		}
		return nil
	})
	verifier = &nativeDependencyReadEngine{envelopeExecutionEngine: engine}
	e.Agents = verifier
	boundary.reconcileNoEffect = true
	run, err := e.Run(t.Context(), req)
	if err == nil || run == nil || len(engine.target.requests) != 1 {
		t.Fatal("expected retained read-only helper interruption", run, err)
	}
	resumed, err := e.Resume(t.Context(), run.ID, nil, true)
	if err != nil || resumed == nil || resumed.Status != RunStatusSucceeded || reads != 2 || len(engine.target.requests) != 1 {
		t.Fatal("recovery must reuse original native result", resumed, err, reads, len(engine.target.requests))
	}
	messages, err := (&WorkerManager{Store: store}).List(t.Context(), run.ID)
	if err != nil || len(messages) != 1 {
		t.Fatal(messages, err)
	}
}

// Provider-shaped SCRIPTED records exercise only normalization/refusal. They
// cannot qualify a live provider or applied effort, and create no worker rows.
func TestHelperNativeDependencyObservationSchemas(t *testing.T) {
	for _, provider := range []string{"codex-app-server", "claude-sdk"} {
		t.Run(provider, func(t *testing.T) {
			observation := map[string]any{"version": 1, "provider": provider, "scope": "thread_configuration", "source": "thread/resume.model", "model": "observed-model", "provider_version": "codex_cli_rs/0.172.0 (fixture)", "session_id": "original-session", "turn_id": "original-turn"}
			if provider == "claude-sdk" {
				observation["scope"] = "last_parent_response"
				observation["source"] = "sdk.assistant.message.model"
				observation["provider_version"] = "claude-agent-sdk@0.3.334"
				delete(observation, "turn_id")
				observation["response_id"] = "original-response"
			}
			result := SessionResult{SessionID: "original-session", ProviderVersion: observation["provider_version"].(string), Outputs: map[string]any{"provider_model_observation": observation}}
			got, err := helperNativeObservation(result)
			if err != nil || got == nil || got.Model != "observed-model" || got.SessionFingerprint != NativeTaskSessionFingerprint(result.SessionID) {
				t.Fatal(got, err)
			}
			for _, injury := range []string{"null", "boolean-version", "fraction-version", "model-space", "model-control", "model-empty", "extra", "wrong-source", "version-bound", "wrong-session", "wrong-turn-type"} {
				changed := cloneJSONMap(observation)
				copy := result
				copy.Outputs = map[string]any{"provider_model_observation": changed}
				switch injury {
				case "null":
					copy.Outputs["provider_model_observation"] = nil
				case "boolean-version":
					changed["version"] = true
				case "fraction-version":
					changed["version"] = 1.5
				case "model-space":
					changed["model"] = "foreign model"
				case "model-control":
					changed["model"] = "foreign\nmodel"
				case "model-empty":
					changed["model"] = ""
				case "extra":
					changed["accepted"] = true
				case "wrong-source":
					changed["source"] = "requested.model"
				case "version-bound":
					changed["provider_version"] = strings.Repeat("x", 257)
					copy.ProviderVersion = changed["provider_version"].(string)
				case "wrong-session":
					changed["session_id"] = "other"
				case "wrong-turn-type":
					if provider == "codex-app-server" {
						changed["turn_id"] = true
					} else {
						changed["response_id"] = true
					}
				}
				if _, err := helperNativeObservation(copy); err == nil {
					t.Fatal("invalid observation accepted", provider, injury)
				}
			}
		})
	}
}
