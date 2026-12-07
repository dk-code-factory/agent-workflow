package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func highEffortFixture() (Worker, WorkerMessage) {
	d := &AgentDefinition{Name: "reviewer", Model: ClaudeNativeHighModel, ReasoningEffort: "high", NativeEffortProfile: ClaudeNativeHighProfile, Source: "agents/reviewer.yaml", Bytes: "original definition", DeveloperInstructions: "Review"}
	w := Worker{ID: "worker", Definition: d}
	m := WorkerMessage{ID: "message", WorkerID: w.ID, TaskAttemptID: "attempt", Status: RunStatusSucceeded, Result: SessionResult{SessionID: "session", Status: RunStatusSucceeded, Outputs: map[string]any{"task_effort": "MODEL_FORGED"}}}
	m.Result.TaskEffort = &NativeTaskEffortEvidence{Profile: ClaudeNativeHighProfile, Model: ClaudeNativeHighModel, Requested: "high", Applied: "high", DefinitionIdentity: NativeTaskDefinitionIdentity(d), Agent: w.ID, InvocationID: m.ID, SessionFingerprint: NativeTaskSessionFingerprint("session")}
	return w, m
}

func TestNativeHighRetainAndTamperedEvidence(t *testing.T) {
	w, m := highEffortFixture()
	providerResult := m.Result
	provisional := providerResult.TaskEffort
	if err := retainNativeTaskEffort(w, m, &m.Result, true); err != nil {
		t.Fatal(err)
	}
	if provisional.TaskAttemptID != "" || m.Result.TaskEffort.TaskAttemptID != "attempt" || m.Result.TaskEffort == provisional {
		t.Fatal("provider receipt alias mutated")
	}
	if err := validateRetainedNativeTaskEffort(w, m); err != nil {
		t.Fatal(err)
	}
	if m.Result.Outputs["task_effort"] != "MODEL_FORGED" {
		t.Fatal("application output changed")
	}
	for _, variant := range []string{"missing", "profile", "model", "requested", "applied", "source", "definition", "agent", "invocation", "attempt", "session", "worker", "repair", "model-override", "repairs"} {
		t.Run(variant, func(t *testing.T) {
			raw, _ := json.Marshal(m)
			var copy WorkerMessage
			_ = json.Unmarshal(raw, &copy)
			worker := w
			d := *w.Definition
			worker.Definition = &d
			switch variant {
			case "missing":
				copy.Result.TaskEffort = nil
			case "profile":
				copy.Result.TaskEffort.Profile = "other"
			case "model":
				copy.Result.TaskEffort.Model = "other"
			case "requested":
				copy.Result.TaskEffort.Requested = "medium"
			case "applied":
				copy.Result.TaskEffort.Applied = "medium"
			case "source":
				d.Bytes += "changed"
			case "definition":
				d.NativeEffortProfile = "changed"
			case "agent":
				copy.Result.TaskEffort.Agent = "other"
			case "invocation":
				copy.ID = "other"
			case "attempt":
				copy.TaskAttemptID = "other"
			case "session":
				copy.Result.SessionID = "other"
			case "worker":
				copy.WorkerID = "other"
			case "repair":
				copy.RepairOnly = true
			case "model-override":
				copy.Model = "other"
			case "repairs":
				copy.Output = &AgentOutputContract{RepairAttempts: 1}
			}
			if err := validateRetainedNativeTaskEffort(worker, copy); !errors.Is(err, ErrActionIntegrity) {
				t.Fatal("changed evidence accepted", err)
			}
		})
	}
	failed := WorkerMessage{Status: RunStatusFailed}
	if err := retainNativeTaskEffort(w, failed, &failed.Result, false); err != nil {
		t.Fatal("failed original requires success evidence", err)
	}
	absent := Worker{Definition: &AgentDefinition{}}
	if err := retainNativeTaskEffort(absent, m, &m.Result, true); err != nil || m.Result.TaskEffort != nil {
		t.Fatal("unrequested evidence exposed", err)
	}
}

func TestNativeHighSnapshotAndAbsentAllowance(t *testing.T) {
	// The exact legacy field order/type is intentionally retained as the oracle.

	legacy := legacyEffortSnapshotAgent{Name: "id", Model: "model", Bytes: "bytes"}
	current := nativeSnapshotAgent{Name: legacy.Name, Model: legacy.Model, Bytes: legacy.Bytes}
	a, _ := json.Marshal(legacy)
	b, _ := json.Marshal(current)
	if !bytes.Equal(a, b) {
		t.Fatal("empty marker changed JSON", string(a), string(b))
	}
	left, right := int64(10000), int64(10000)
	if !nativeSnapshotWeight(reflect.ValueOf(legacy), &left, 0) || !nativeSnapshotWeight(reflect.ValueOf(current), &right, 0) || left != right {
		t.Fatal("empty marker charged allowance", left, right)
	}
	boundary := int64(10000) - left
	for _, size := range []int64{boundary - 1, boundary, boundary + 1} {
		x, y := size, size
		if nativeSnapshotWeight(reflect.ValueOf(legacy), &x, 0) != nativeSnapshotWeight(reflect.ValueOf(current), &y, 0) || x != y {
			t.Fatal("legacy boundary changed", size, x, y)
		}
	}
	w, _ := highEffortFixture()
	all := map[string]*Workflow{"workflows/main.yml": {Jobs: map[string]Job{"review": {Steps: []Step{{Uses: "agent/run", Definition: w.Definition}}}}}}
	compact, err := compactNativeDefinitions(t.Context(), all)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := compact.hydrate()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(all, restored) {
		t.Fatal("high marker lost in snapshot", restored)
	}
}

func TestNativeHighFrozenWaitRejectsMailboxAndFrozenDrift(t *testing.T) {
	for _, variant := range []string{"valid", "mailbox", "frozen", "frozen-worker"} {
		t.Run(variant, func(t *testing.T) {
			m, req := waitFixture(t)
			w, err := m.Get(t.Context(), req.RunID, req.WorkerID)
			if err != nil {
				t.Fatal(err)
			}
			high, msg := highEffortFixture()
			w.Definition = high.Definition
			msg.ID, msg.WorkerID, msg.TaskAttemptID = req.MessageID, w.ID, "attempt"
			msg.Result.TaskEffort.Agent, msg.Result.TaskEffort.InvocationID = w.ID, msg.ID
			if err = retainNativeTaskEffort(w, msg, &msg.Result, true); err != nil {
				t.Fatal(err)
			}
			msg.FinishedAt = time.Now()
			raw, _ := json.Marshal(w)
			if _, err = m.Store.db.Exec("UPDATE workers SET record=? WHERE id=?", raw, w.ID); err != nil {
				t.Fatal(err)
			}
			raw, _ = json.Marshal(msg)
			if _, err = m.Store.db.Exec("UPDATE messages SET record=? WHERE id=?", raw, msg.ID); err != nil {
				t.Fatal(err)
			}
			got, err := m.WaitMessage(t.Context(), req)
			if err != nil || got.Result.TaskEffort == nil {
				t.Fatal(got, err)
			}
			if variant == "mailbox" {
				msg.Result.TaskEffort.Applied = "medium"
				raw, _ = json.Marshal(msg)
				_, err = m.Store.db.Exec("UPDATE messages SET record=? WHERE id=?", raw, msg.ID)
			}
			if variant == "frozen" || variant == "frozen-worker" {
				var r workerWait
				if err = m.Store.db.QueryRow("SELECT record FROM worker_waits WHERE run_id=? AND operation_id=?", req.RunID, req.OperationID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err = json.Unmarshal(raw, &r); err != nil {
					t.Fatal(err)
				}
				if variant == "frozen" {
					r.Result.Result.TaskEffort = nil
				} else {
					r.Result.WorkerID = "other"
				}
				raw, _ = json.Marshal(r)
				_, err = m.Store.db.Exec("UPDATE worker_waits SET record=? WHERE run_id=? AND operation_id=?", raw, req.RunID, req.OperationID)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = m.WaitMessage(context.Background(), req)
			if variant == "valid" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrActionIntegrity) {
				t.Fatal("tampered read accepted", err)
			}
		})
	}
}

func TestNativeHighSDKCheckpointRetainsProvisionalReceipt(t *testing.T) {
	store, ctx, id := sdkAttemptFixture(t)
	manager := &WorkerManager{Store: store}
	w, err := manager.Get(ctx, id.RunID, id.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := manager.Messages(ctx, id.RunID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	msg := messages[0]
	msg.TaskAttemptID = "attempt"
	high, original := highEffortFixture()
	w.Definition = high.Definition
	raw, _ := json.Marshal(w)
	if _, err = store.db.Exec("UPDATE workers SET record=? WHERE id=?", raw, w.ID); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(msg)
	if _, err = store.db.Exec("UPDATE messages SET record=? WHERE id=?", raw, msg.ID); err != nil {
		t.Fatal(err)
	}
	if err = BeginManagedSDKInvocation(ctx, id.RunID, id.ID, "fixture"); err != nil {
		t.Fatal(err)
	}
	result := original.Result
	result.ProviderStatus = "success"
	result.ProviderVersion = "claude-agent-sdk@0.3.334"
	result.TaskEffort.Agent, result.TaskEffort.InvocationID = w.ID, msg.ID
	result.Outputs = map[string]any{"text": "original", "cost_usd": float64(0), "usage": map[string]any{"input_tokens": 16, "output_tokens": 5, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}}
	if err = store.ObserveUsage(ctx, id, UsageUpdate{Key: "sdk-response:known-terminal", Provider: "claude-sdk", Model: "fixture", SessionID: "session", Usage: result.Outputs["usage"].(map[string]any), Incomplete: true}); err != nil {
		t.Fatal(err)
	}
	ctx = context.WithValue(ctx, managedSDKTerminalKey{}, manager.sdkTerminalRecorder(w, msg, nil))
	if err = CheckpointManagedSDKTerminal(ctx, result); err != nil {
		t.Fatal(err)
	}
	for read := 0; read < 2; read++ {
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, retained, err := readManagedSDKAttempt(ctx, tx, msg.ID)
		tx.Rollback()
		if err != nil {
			t.Fatal(err)
		}
		if retained.Terminal == nil || retained.Terminal.TaskEffort == nil || retained.Terminal.TaskEffort.TaskAttemptID != "" {
			t.Fatal("checkpoint missing provisional binding", retained)
		}
		provider := *retained.Terminal
		before, err := managedResultDigest(provider)
		if err != nil {
			t.Fatal(err)
		}
		completed := provider
		if err = retainNativeTaskEffort(w, msg, &completed, true); err != nil {
			t.Fatal(err)
		}
		after, _ := managedResultDigest(provider)
		if before != after || completed.TaskEffort.TaskAttemptID != msg.TaskAttemptID {
			t.Fatal("controller stamping mutated original provider checkpoint")
		}
		msg.Status = RunStatusSucceeded
		msg.Result = completed
		if err = validateRetainedNativeTaskEffort(w, msg); err != nil {
			t.Fatal(err)
		}
		tx, err = store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		err = settleManagedSDKAttempt(ctx, tx, w, msg, provider)
		tx.Rollback()
		if err != nil {
			t.Fatal("original terminal no longer settles", err)
		}
	}
}

type legacyEffortSnapshotAgent struct {
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	Instructions string            `json:"instructions"`
	Model        string            `json:"model"`
	Reasoning    string            `json:"reasoning"`
	ToolPolicy   string            `json:"tool_policy"`
	Source       string            `json:"source"`
	Bytes        string            `json:"bytes"`
	NativePolicy *NativeTaskPolicy `json:"native_policy,omitempty"`
}

// Only the intentionally omitted empty profile is projected away. The original
// field-walking oracle remains unchanged and sees all legacy graph material.
func legacyEffortSnapshotGraph(d *nativeSnapshotDefinitions) any {
	agents := make(map[string]legacyEffortSnapshotAgent, len(d.Agents))
	for k, a := range d.Agents {
		agents[k] = legacyEffortSnapshotAgent{a.Name, a.Description, a.Instructions, a.Model, a.Reasoning, a.ToolPolicy, a.Source, a.Bytes, a.NativePolicy}
	}
	return &struct {
		Workflows map[string]*nativeSnapshotWorkflow
		Agents    map[string]legacyEffortSnapshotAgent
		Text      map[string]string
		Skills    *NativePlanSkillBindings
	}{d.Workflows, agents, d.Text, d.Skills}
}

type nativeHighTerminalSession struct {
	fakeSession
	calls           int
	afterCheckpoint func(context.Context) error
}

func (s *nativeHighTerminalSession) AdmitNativeTask(d *AgentDefinition) (*AgentDefinition, error) {
	copy := *d
	if err := validateNativeTaskEffort(d); err != nil {
		return nil, err
	}
	if d.ReasoningEffort == "high" {
		copy.NativeEffortProfile = ClaudeNativeHighProfile
	}
	return &copy, nil
}
func (s *nativeHighTerminalSession) UsageProvider(string, string) (string, string) {
	return "claude-sdk", ClaudeNativeHighModel
}
func (s *nativeHighTerminalSession) RunTurn(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
	s.calls++
	result := SessionResult{Status: RunStatusSucceeded, SessionID: "original-session", ProviderStatus: "success", ProviderVersion: "claude-agent-sdk@0.3.334", Outputs: map[string]any{"text": "original"}}
	result.TaskEffort = &NativeTaskEffortEvidence{Profile: ClaudeNativeHighProfile, Model: ClaudeNativeHighModel, Requested: "high", Applied: "high", DefinitionIdentity: NativeTaskDefinitionIdentity(req.Definition), Agent: req.ParentWorkerID, InvocationID: req.InvocationID, SessionFingerprint: NativeTaskSessionFingerprint(result.SessionID)}
	if err := BeginManagedSDKInvocation(ctx, req.RunID, req.InvocationID, ClaudeNativeHighModel); err != nil {
		return result, err
	}
	emit(ProviderEvent{Type: "session", SessionID: result.SessionID})
	usage := map[string]any{"input_tokens": 16, "output_tokens": 5, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
	if err := req.ObserveUsage(UsageUpdate{Key: "sdk-response:original", Provider: "claude-sdk", Model: ClaudeNativeHighModel, SessionID: result.SessionID, Usage: usage, Incomplete: true}); err != nil {
		return result, err
	}
	result.Outputs["usage"], result.Outputs["cost_usd"] = usage, float64(0)
	if err := CheckpointManagedSDKTerminal(ctx, result); err != nil {
		return result, err
	}
	if s.afterCheckpoint != nil {
		return result, s.afterCheckpoint(ctx)
	}
	return result, nil
}

func TestNativeHighWorkerRecoversOriginalTerminalWithoutRunnerReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m, runID := workerFixture(t, &fakeSession{})
	run, _, err := m.Store.Load(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Store.Claim(ctx, run, RunStatusRunning); err != nil {
		t.Fatal(err)
	}
	f := &nativeHighTerminalSession{}
	m.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return f, []string{"Read"}, nil, nil
	}
	high, _ := highEffortFixture()
	w, err := m.Spawn(ctx, WorkerSpec{RunID: runID, Role: "reviewer", Turns: 2, Tools: []string{"Read"}, Definition: high.Definition})
	if err != nil {
		t.Fatal(err)
	}
	// The actual native task boundary supplies the durable attempt identity.
	msg, err := m.sendTask(ctx, runID, w.ID, "original", AgentRequest{InvocationID: "attempt", Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	f.afterCheckpoint = func(tc context.Context) error { return m.Store.Claim(tc, run, RunStatusRunning) }
	m.turn(ctx, w, nil)
	if err = m.Store.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	current, err := m.Store.QueueResume(ctx, runID, "new-owner", true, 128)
	if err != nil {
		t.Fatal(err)
	}
	current.Status = RunStatusRunning
	if err = m.Store.Claim(ctx, current, RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	if err = m.Init(ctx); err != nil {
		t.Fatal(err)
	}
	w, err = m.Get(ctx, runID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := m.admitManagedCodexRecovery(ctx, w)
	if err != nil || candidate == nil {
		t.Fatal(candidate, err)
	}
	recoveryCtx := context.WithValue(ctx, managedCodexResumeKey{}, managedCodexResumeContext{message: candidate.message, recovery: candidate.recovery, sdk: candidate.sdk})
	m.turn(recoveryCtx, candidate.worker, nil)
	messages, err := m.Messages(ctx, runID, w.ID)
	if err != nil || len(messages) != 1 {
		t.Fatal(messages, err)
	}
	got := messages[0]
	if got.ID != msg.ID || got.Status != RunStatusSucceeded || f.calls != 1 || got.Result.TaskEffort == nil || got.Result.TaskEffort.TaskAttemptID != "attempt" {
		t.Fatal("original terminal replayed or lost evidence", got, f.calls)
	}
	if err = validateRetainedNativeTaskEffort(w, got); err != nil {
		t.Fatal(err)
	}
	if err = managedWorkerHold(ctx, m.Store.db, w.ID); err != nil {
		t.Fatal("original remains held", err)
	}
}
