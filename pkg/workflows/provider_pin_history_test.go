package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

var providerPinPrerequisite = errors.New("current runtime prerequisite refused")

type providerPinRouteProbe struct {
	*nativeTaskFixture
	admissions, retained, preflights int
}

func (p *providerPinRouteProbe) AdmitNativeTask(*AgentDefinition) (*AgentDefinition, error) {
	p.admissions++
	return nil, providerPinPrerequisite
}
func (p *providerPinRouteProbe) ValidateRetainedNativeTask(*AgentDefinition) error {
	p.retained++
	return nil
}
func (p *providerPinRouteProbe) AdmitSkillTask(s *SkillInvocation) (*SkillInvocation, error) {
	p.admissions++
	copy := *s
	return &copy, nil
}
func (p *providerPinRouteProbe) ValidateRetainedSkillTask(*SkillInvocation) error {
	p.retained++
	return nil
}
func (p *providerPinRouteProbe) SkillTaskPreflight(context.Context, *SkillInvocation, string) error {
	p.preflights++
	return providerPinPrerequisite
}

func TestProviderPinHistoryCurrentPreflightIsPreserved(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			p := &providerPinRouteProbe{nativeTaskFixture: &nativeTaskFixture{}}
			e := &Executor{Agents: p}
			profile := ClaudeNativeHighProfile
			if legacy {
				profile = legacyClaudeNativeHighProfile
			}
			d := &AgentDefinition{Name: "reviewer", Model: ClaudeNativeHighModel, ReasoningEffort: "high", NativeEffortProfile: profile}
			wf := map[string]*Workflow{"workflows/main.yml": {Jobs: map[string]Job{"review": {Steps: []Step{{ID: "task", Uses: "agent/run", Definition: d}}}}}}
			err := e.validateNativeTaskPolicies(wf)
			if legacy {
				if err != nil || p.retained != 1 || p.admissions != 0 {
					t.Fatal(err, p)
				}
			} else if !errors.Is(err, providerPinPrerequisite) || p.admissions != 1 || p.retained != 0 {
				t.Fatal("current native preflight bypassed", err, p)
			}
			p.admissions, p.retained = 0, 0
			skillProfile := "claude-sdk@0.3.334/local-skill-v1"
			if legacy {
				skillProfile = "claude-sdk@0.3.332/local-skill-v1"
			}
			plan := &SkillInvocation{Version: 1, Profile: skillProfile, Binding: SkillBinding{Assets: &AssetBundle{}}, Model: "captured"}
			plan.ID = skillPlanID(plan)
			err = e.validateRetainedSkill(t.Context(), plan)
			if legacy {
				if err != nil || p.retained != 1 || p.admissions != 0 || p.preflights != 0 {
					t.Fatal(err, p)
				}
			} else if !errors.Is(err, providerPinPrerequisite) || p.admissions != 1 || p.preflights != 1 || p.retained != 0 {
				t.Fatal("current skill prerequisite bypassed", err, p)
			}
		})
	}
}

// The initial fixture implements the original SDK controller. After the owner
// cut it enforces current-only admission, with a separate error-only historical
// definition validator. RunTurn must never be called for the saved terminal.
type providerPinHistorySession struct {
	fakeSession
	manager         *WorkerManager
	calls           int
	current         bool
	afterCheckpoint func(context.Context) error
	costs           []float64
}

func (s *providerPinHistorySession) AdmitNativeTask(d *AgentDefinition) (*AgentDefinition, error) {
	c := *d
	profile := "claude-sdk@0.3.332/cli-2.1.332/sonnet46-native-high-v1"
	if s.current {
		profile = ClaudeNativeHighProfile
	}
	if d.ReasoningEffort == "high" {
		c.NativeEffortProfile = profile
	}
	if d.NativeEffortProfile != "" && d.NativeEffortProfile != c.NativeEffortProfile {
		return nil, fmt.Errorf("retained effort requires original runtime")
	}
	if d.ToolPolicy == "read-only" {
		p := "claude-sdk@0.3.332/native-task-read-only-v1"
		if s.current {
			p = "claude-sdk@0.3.334/native-task-read-only-v1"
		}
		c.NativePolicy = &NativeTaskPolicy{Mode: "read-only", Provider: "claude-sdk", Profile: p, NativeTools: []string{"Read"}}
		if d.NativePolicy != nil && actionHash(d.NativePolicy) != actionHash(c.NativePolicy) {
			return nil, fmt.Errorf("retained policy requires original runtime")
		}
	}
	return &c, nil
}
func (s *providerPinHistorySession) ValidateRetainedNativeTask(d *AgentDefinition) error {
	if d == nil {
		return nil
	}
	if d.NativeEffortProfile != "" && d.NativeEffortProfile != "claude-sdk@0.3.332/cli-2.1.332/sonnet46-native-high-v1" {
		return fmt.Errorf("wrong original effort")
	}
	if d.NativePolicy != nil && d.NativePolicy.Profile != "claude-sdk@0.3.332/native-task-read-only-v1" {
		return fmt.Errorf("wrong original policy")
	}
	return nil
}
func (s *providerPinHistorySession) UsageProvider(string, string) (string, string) {
	return "claude-sdk", "claude-sonnet-4-6"
}
func (s *providerPinHistorySession) RunTurn(ctx context.Context, req SessionRequest, emit func(ProviderEvent)) (SessionResult, error) {
	s.calls++
	r := SessionResult{Status: RunStatusSucceeded, SessionID: "original-session", ProviderStatus: "success", ProviderVersion: "claude-agent-sdk@0.3.332", Outputs: map[string]any{"text": "original"}}
	if req.Definition.NativeEffortProfile != "" {
		r.TaskEffort = &NativeTaskEffortEvidence{Profile: req.Definition.NativeEffortProfile, Model: req.Definition.Model, Requested: "high", Applied: "high", DefinitionIdentity: NativeTaskDefinitionIdentity(req.Definition), Agent: req.ParentWorkerID, InvocationID: req.InvocationID, SessionFingerprint: NativeTaskSessionFingerprint(r.SessionID)}
	}
	if req.Definition.NativePolicy != nil {
		r.TaskPolicy = &NativeTaskPolicyEvidence{Grant: *req.Definition.NativePolicy, Agent: req.ParentWorkerID, InvocationID: req.InvocationID, SessionFingerprint: NativeTaskSessionFingerprint(r.SessionID)}
	}
	if err := legacyOracleBeginManagedSDKInvocation(ctx, req.RunID, req.InvocationID, "claude-sonnet-4-6"); err != nil {
		return r, err
	}
	emit(ProviderEvent{Type: "session", SessionID: r.SessionID})
	usage := map[string]any{"input_tokens": 16, "output_tokens": 5, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
	if err := req.ObserveUsage(UsageUpdate{Key: "sdk-response:original", Provider: "claude-sdk", Model: "claude-sonnet-4-6", SessionID: r.SessionID, Usage: usage, Incomplete: true}); err != nil {
		return r, err
	}
	r.Outputs["usage"], r.Outputs["cost_usd"] = usage, float64(0)
	if len(s.costs) >= s.calls {
		r.Outputs["cost_usd"] = s.costs[s.calls-1]
	}
	w, err := s.manager.Get(ctx, req.RunID, req.ParentWorkerID)
	if err != nil {
		return r, err
	}
	messages, err := s.manager.Messages(ctx, req.RunID, w.ID)
	if err != nil {
		return r, fmt.Errorf("original message: %v", err)
	}
	var original *WorkerMessage
	for index := range messages {
		if messages[index].ID == req.InvocationID {
			original = &messages[index]
		}
	}
	if original == nil {
		return r, fmt.Errorf("original message is missing")
	}
	if err = s.manager.legacyOracleSDKTerminalRecorder(w, *original, nil)(ctx, r); err != nil {
		return r, err
	}
	if s.afterCheckpoint != nil {
		return r, s.afterCheckpoint(ctx)
	}
	return r, nil
}

func TestProviderPinHistorySavedSDKTerminalOwnerLoss(t *testing.T) {
	for _, policy := range []bool{false, true} {
		for _, injury := range []string{"", "context-terminal", "saved-terminal", "profile-mix", "active"} {
			t.Run(fmt.Sprintf("read-only=%t/%s", policy, injury), func(t *testing.T) { providerPinHistoryRecovery(t, policy, injury) })
		}
	}
}
func providerPinHistoryRecovery(t *testing.T, policy bool, injury string) {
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
	f := &providerPinHistorySession{manager: m}
	m.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return f, []string{"Read"}, nil, nil
	}
	high := Worker{Definition: &AgentDefinition{Name: "reviewer", Model: "claude-sonnet-4-6", ReasoningEffort: "high", NativeEffortProfile: "claude-sdk@0.3.332/cli-2.1.332/sonnet46-native-high-v1", Source: "agents/reviewer.yaml", Bytes: "original definition", DeveloperInstructions: "Review"}}
	if policy {
		high.Definition = &AgentDefinition{Name: "reviewer", Model: "claude-sonnet-4-6", ToolPolicy: "read-only", NativePolicy: &NativeTaskPolicy{Mode: "read-only", Provider: "claude-sdk", Profile: "claude-sdk@0.3.332/native-task-read-only-v1", NativeTools: []string{"Read"}}, Source: "agents/reviewer.yaml", Bytes: "original read-only definition", DeveloperInstructions: "Review"}
	}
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
	switch injury {
	case "context-terminal":
		copied := *candidate.sdk
		terminal := *copied.Terminal
		terminal.ProviderVersion = "claude-agent-sdk@0.3.334"
		copied.Terminal = &terminal
		candidate.sdk = &copied
	case "saved-terminal", "profile-mix", "active":
		tx, e := m.Store.db.BeginTx(ctx, nil)
		if e != nil {
			t.Fatal(e)
		}
		fields, a, e := readManagedSDKAttempt(ctx, tx, msg.ID)
		if e != nil {
			t.Fatal(e)
		}
		if injury == "saved-terminal" {
			a.Terminal.ProviderVersion = "claude-agent-sdk@0.3.334"
		}
		if injury == "profile-mix" {
			a.Profile = managedSDKProfile
		}
		if injury == "active" {
			a.State = "active"
			a.Terminal = nil
		}
		if e = putManagedSDKAttempt(ctx, tx, msg.ID, fields, a); e != nil {
			t.Fatal(e)
		}
		if e = tx.Commit(); e != nil {
			t.Fatal(e)
		}
	}
	recoveryCtx := context.WithValue(ctx, managedCodexResumeKey{}, managedCodexResumeContext{message: candidate.message, recovery: candidate.recovery, sdk: candidate.sdk})
	f.current = true
	if injury == "" {
		checkCtx := fenceContext(recoveryCtx, &candidate.run)
		if accepted, e := m.validateRetainedSDKRecovery(checkCtx, candidate.worker, candidate.message, candidate.sdk, f); e != nil || !accepted {
			t.Fatal("saved terminal validation", accepted, e)
		}
	}
	m.turn(recoveryCtx, candidate.worker, nil)
	messages, err := m.Messages(ctx, runID, w.ID)
	if err != nil || len(messages) != 1 {
		t.Fatal(messages, err)
	}
	got := messages[0]
	if injury != "" {
		if got.Status == RunStatusSucceeded || f.calls != 1 {
			t.Fatal("injured terminal replayed/accepted", got, f.calls)
		}
		return
	}
	if got.ID != msg.ID || got.Status != RunStatusSucceeded || f.calls != 1 || !policy && (got.Result.TaskEffort == nil || got.Result.TaskEffort.TaskAttemptID != "attempt") || policy && (got.Result.TaskPolicy == nil || got.Result.TaskPolicy.TaskAttemptID != "attempt") {
		t.Fatal("original terminal replayed or lost evidence", got, f.calls)
	}
	if err = validateRetainedNativeTaskEffort(w, got); err != nil {
		t.Fatal(err)
	}
	if err = validateRetainedNativeTaskPolicy(w, got); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err = m.Store.db.QueryRowContext(ctx, `SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key='final'`, msg.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var final UsageObservation
	if err = json.Unmarshal(raw, &final); err != nil || final.CounterBasis != "claude-sdk@0.3.332/broker-stream-v1/cumulative-cost-v1" {
		t.Fatal("original cost namespace changed", final, err)
	}
	if err = validateWorkerNativePolicy(w, f); err == nil {
		t.Fatal("old controls admitted a fresh current SDK turn")
	}
	if err = managedWorkerHold(ctx, m.Store.db, w.ID); err != nil {
		t.Fatal("original remains held", err)
	}
}

func TestProviderPinHistoryUnknownOriginalRemainsHeld(t *testing.T) {
	store, ctx, id := sdkAttemptFixture(t)
	if err := legacyOracleBeginManagedSDKInvocation(ctx, id.RunID, id.ID, "fixture"); err != nil {
		t.Fatal(err)
	}
	var original []byte
	if err := store.db.QueryRow(`SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key=?`, id.ID, managedSDKAttemptKey).Scan(&original); err != nil {
		t.Fatal(err)
	}
	if err := BindManagedSDKModel(ctx, id.RunID, id.ID, "fixture", "current-model"); err == nil {
		t.Fatal("old active attempt acquired a current model binding")
	}
	if err := BeginManagedSDKInvocation(ctx, id.RunID, id.ID, "fixture"); err == nil {
		t.Fatal("fresh attempt borrowed consumed admission")
	}
	if err := store.ObserveUsage(ctx, id, UsageUpdate{Key: "sdk-response:known", Provider: "claude-sdk", Model: "fixture", SessionID: "session", Usage: map[string]any{"input_tokens": 16, "output_tokens": 5}, Incomplete: true}); err != nil {
		t.Fatal(err)
	}
	manager := &WorkerManager{Store: store, Factory: func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return &fakeSession{}, nil, nil, nil
	}}
	w, err := manager.Get(ctx, id.RunID, id.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := manager.Messages(ctx, id.RunID, id.WorkerID)
	if err != nil || len(messages) != 1 {
		t.Fatal(messages, err)
	}
	msg := messages[0]
	w.Status = RunStatusNeedsAttention
	msg.Status = RunStatusFailed
	msg.UnsafeFailureClass = "integrity"
	raw, _ := json.Marshal(w)
	if _, err = store.db.Exec(`UPDATE workers SET status=?,record=? WHERE id=?`, w.Status, raw, w.ID); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(msg)
	if _, err = store.db.Exec(`UPDATE messages SET status=?,record=? WHERE id=?`, msg.Status, raw, msg.ID); err != nil {
		t.Fatal(err)
	}
	if err = manager.Resume(ctx, id.RunID, w.ID); err == nil {
		t.Fatal("public Resume dropped original unknown SDK attempt")
	}
	if _, err = manager.Send(ctx, id.RunID, w.ID, "new-request", "must not run"); err == nil {
		t.Fatal("new SDK work bypassed original hold")
	}
	state := store.Dir
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSQLite(state)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	manager.Store = reopened
	if err = manager.Resume(context.Background(), id.RunID, w.ID); err == nil {
		t.Fatal("SQLite restart erased SDK original attempt hold")
	}
	report, err := reopened.Usage(context.Background(), id.RunID)
	if err != nil || report.Summary.Complete || report.Summary.InputTokens == nil || *report.Summary.InputTokens != 16 {
		t.Fatal("original known charges lost or unknown declared complete", report, err)
	}
	current, err := manager.Get(context.Background(), id.RunID, w.ID)
	if err != nil || current.Remaining != 0 {
		t.Fatal(current, err)
	}
	reloaded, err := manager.Messages(context.Background(), id.RunID, w.ID)
	if err != nil || len(reloaded) != 1 || reloaded[0].ID != msg.ID || !reloaded[0].StartedAt.Equal(msg.StartedAt) {
		t.Fatal("restart changed original message/deadline", reloaded, err)
	}
	var retained []byte
	if err = reopened.db.QueryRow(`SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key=?`, id.ID, managedSDKAttemptKey).Scan(&retained); err != nil || string(original) != string(retained) {
		t.Fatal("unknown original attempt rewritten", err)
	}
}

func TestProviderPinHistoryOriginalCostSurvivesReopen(t *testing.T) {
	store, ctx, id := sdkAttemptFixture(t)
	if err := legacyOracleBeginManagedSDKInvocation(ctx, id.RunID, id.ID, "fixture"); err != nil {
		t.Fatal(err)
	}
	m := &WorkerManager{Store: store}
	w, err := m.Get(ctx, id.RunID, id.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := m.Messages(ctx, id.RunID, w.ID)
	if err != nil || len(msgs) != 1 {
		t.Fatal(msgs, err)
	}
	usage := map[string]any{"input_tokens": 16, "output_tokens": 5, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
	if err = store.ObserveUsage(ctx, id, UsageUpdate{Key: "sdk-response:original", Provider: "claude-sdk", Model: "fixture", SessionID: "session", Usage: usage, Incomplete: true}); err != nil {
		t.Fatal(err)
	}
	r := SessionResult{Status: RunStatusSucceeded, ProviderStatus: "success", ProviderVersion: "claude-agent-sdk@0.3.332", SessionID: "session", Outputs: map[string]any{"text": "original", "usage": usage, "cost_usd": float64(.001)}}
	if err = m.legacyOracleSDKTerminalRecorder(w, msgs[0], nil)(ctx, r); err != nil {
		t.Fatal(err)
	}
	msg := msgs[0]
	msg.Status = RunStatusSucceeded
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = settleManagedSDKAttempt(ctx, tx, w, msg, r); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var before []byte
	if err = store.db.QueryRow(`SELECT record FROM usage_session_counters WHERE origin_id=?`, id.RunID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	dir := store.Dir
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id.SessionID = "session"
	tx, err = store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = observeManagedSDKFinalTx(ctx, tx, id, r); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var after []byte
	if err = store.db.QueryRow(`SELECT record FROM usage_session_counters WHERE origin_id=?`, id.RunID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("original counter rewritten or charged twice")
	}
	tx, err = store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = validateManagedSDKRetainedCost(ctx, tx, id); err == nil {
		t.Fatal("old namespace authorized a new current SDK continuation")
	}
	changed := r
	changed.Outputs = cloneJSONMap(r.Outputs)
	changed.Outputs["cost_usd"] = float64(.002)
	if err = observeManagedSDKFinalTx(ctx, tx, id, changed); err == nil {
		t.Fatal("changed saved terminal accepted")
	}
	changed = r
	changed.ProviderVersion = "claude-agent-sdk@0.3.334"
	if err = observeManagedSDKFinalTx(ctx, tx, id, changed); err == nil {
		t.Fatal("new provider version borrowed original cost namespace")
	}
}

// Both terminal records are written by the original 332 private checkpoint.
// Removing only the cumulative counter must not charge the first turn twice.
func TestProviderPinHistoryLaterTerminalCannotRecreateLostCounter(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost=%t", lost), func(t *testing.T) { providerPinHistoryLaterTerminalCost(t, lost) })
	}
}

func providerPinHistoryLaterTerminalCost(t *testing.T, lost bool) {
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
	f := &providerPinHistorySession{manager: m, costs: []float64{.001, .002}}
	m.Factory = func(context.Context, string, string, []string) (SessionRunner, []string, map[string]string, error) {
		return f, nil, nil, nil
	}
	w, err := m.Spawn(ctx, WorkerSpec{RunID: runID, Role: "reviewer", Turns: 2, Definition: &AgentDefinition{Name: "reviewer", Model: "claude-sonnet-4-6", Source: "agents/reviewer.yaml", Bytes: "original definition", DeveloperInstructions: "Review"}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := m.sendTask(ctx, runID, w.ID, "first", AgentRequest{InvocationID: "first-attempt", Prompt: "review first"})
	if err != nil {
		t.Fatal(err)
	}
	m.turn(ctx, w, nil)
	var firstRaw []byte
	if err = m.Store.db.QueryRow(`SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key='final'`, first.ID).Scan(&firstRaw); err != nil {
		t.Fatal(err)
	}
	var final UsageObservation
	if err = json.Unmarshal(firstRaw, &final); err != nil || !final.Complete || final.CounterBasis != legacySDKProfile+"/cumulative-cost-v1" || final.DeltaCostUSD == nil || *final.DeltaCostUSD != .001 {
		t.Fatal("first original terminal did not establish genuine old highwater", final, err)
	}
	w, err = m.Get(ctx, runID, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.sendTask(ctx, runID, w.ID, "second", AgentRequest{InvocationID: "second-attempt", Prompt: "review second"})
	if err != nil {
		t.Fatal(err)
	}
	f.afterCheckpoint = func(tc context.Context) error {
		if !lost {
			return nil
		}
		if f.calls != 2 {
			return fmt.Errorf("unexpected original call count %d", f.calls)
		}
		result, e := m.Store.db.ExecContext(tc, `DELETE FROM usage_session_counters WHERE origin_id=? AND scope_key=?`, runID, "claude-sdk\x00original-session\x00"+legacySDKProfile+"/cumulative-cost-v1")
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			return fmt.Errorf("expected only one original counter, got %d", n)
		}
		return nil
	}
	m.turn(ctx, w, nil)
	var counterCount, secondFinalCount int
	if err = m.Store.db.QueryRow(`SELECT count(*) FROM usage_session_counters WHERE origin_id=?`, runID).Scan(&counterCount); err != nil {
		t.Fatal(err)
	}
	if err = m.Store.db.QueryRow(`SELECT count(*) FROM usage_observations WHERE invocation_id=? AND observation_key='final'`, second.ID).Scan(&secondFinalCount); err != nil {
		t.Fatal(err)
	}
	var after []byte
	if err = m.Store.db.QueryRow(`SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key='final'`, first.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if !lost {
		var secondRaw []byte
		if err = m.Store.db.QueryRow(`SELECT record FROM usage_observations WHERE invocation_id=? AND observation_key='final'`, second.ID).Scan(&secondRaw); err != nil {
			t.Fatal(err)
		}
		var secondFinal UsageObservation
		if err = json.Unmarshal(secondRaw, &secondFinal); err != nil || !secondFinal.Complete || secondFinal.DeltaCostUSD == nil || *secondFinal.DeltaCostUSD != .001 || secondFinal.CounterBasis != legacySDKProfile+"/cumulative-cost-v1" {
			t.Fatal("normal original second cost changed", secondFinal, err)
		}
		if f.calls != 2 || counterCount != 1 || secondFinalCount != 1 || string(after) != string(firstRaw) {
			t.Fatal("normal original accounting changed", f.calls, counterCount, secondFinalCount)
		}
		return
	}
	if f.calls != 2 || counterCount != 0 || secondFinalCount != 0 || string(after) != string(firstRaw) {
		t.Fatal("lost highwater was reset or prior cost changed", f.calls, counterCount, secondFinalCount)
	}
	tx, err := m.Store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, attempt, err := readManagedSDKAttempt(ctx, tx, second.ID)
	if err != nil || attempt.State != "terminal" || attempt.Profile != legacySDKProfile || attempt.Terminal == nil || attempt.Terminal.ProviderVersion != "claude-agent-sdk@0.3.332" {
		t.Fatal("original later terminal uncertainty lost", attempt, err)
	}
}
