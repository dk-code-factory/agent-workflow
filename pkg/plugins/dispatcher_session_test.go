package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func dispatchSessionFixture(t *testing.T) (DispatchSessionIntent, json.RawMessage) {
	t.Helper()
	i, raw := dispatchProtocolFixture(t)
	return DispatchSessionIntent{Intent: i, CorrelationKey: "assignment-1", Purpose: "validation", ResultWorkflow: "workflows/main.yml", ResultJob: "review", ResultStep: "validate", ExpectedIdentity: strings.Repeat("e", 64)}, raw
}
func sessionFixtureProjection(i DispatchSessionIntent) *workflows.DispatchProjection {
	return &workflows.DispatchProjection{Version: 1, RunID: strings.Repeat("a", 32), Status: workflows.RunStatusSucceeded, Provenance: i.Provenance(), Package: workflows.DispatchPackageIdentity{Name: "demo", Version: "1.0.0", EngineVersion: "0.2.2", Skill: i.Intent.Scope.Skill, Workflow: "workflows/main.yml", Digest: i.Intent.DerivedDigest, HostDigest: i.Intent.Scope.HostDigest}}
}
func TestDispatcherSessionClosedScopeAndIndependentCorrelations(t *testing.T) {
	i, request := dispatchSessionFixture(t)
	starts := map[string]int{}
	ops := DispatcherOperations{
		LookupSession: func(context.Context, DispatchSessionIntent) (*workflows.DispatchProjection, error) {
			return nil, sql.ErrNoRows
		},
		StartSession: func(_ context.Context, i DispatchSessionIntent) (*workflows.DispatchProjection, error) {
			starts[i.CorrelationKey]++
			return sessionFixtureProjection(i), nil
		},
	}
	b, err := newDispatcherBridge(i.Intent.Scope, request, ops)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := b.handle(t.Context(), dispatchProtocolCall(t, "lookup_session", i))
	if err != nil || string(raw) != `{"found":false}` || len(starts) != 0 {
		t.Fatal("lookup authorized dispatch", string(raw), err)
	}
	for _, key := range []string{"assignment-1", "assignment-2"} {
		session := i
		session.CorrelationKey = key
		if _, err = b.handle(t.Context(), dispatchProtocolCall(t, "start_session", session)); err != nil {
			t.Fatal(err)
		}
		if _, err = b.handle(t.Context(), dispatchProtocolCall(t, "start_session", session)); !errors.Is(err, errDispatchUncertain) {
			t.Fatal("duplicate transport was retried", err)
		}
	}
	if starts["assignment-1"] != 1 || starts["assignment-2"] != 1 {
		t.Fatal("subsidiary keys collapsed", starts)
	}
	b.ops.LookupSession = func(_ context.Context, session DispatchSessionIntent) (*workflows.DispatchProjection, error) {
		return sessionFixtureProjection(session), nil
	}
	reconciled, err := b.handle(t.Context(), dispatchProtocolCall(t, "start_session", i))
	if err != nil || !strings.Contains(string(reconciled), strings.Repeat("a", 32)) || starts["assignment-1"] != 1 {
		t.Fatal("known original outcome was not reconciled", string(reconciled), err, starts)
	}

	for _, mutate := range []func(*DispatchSessionIntent){
		func(i *DispatchSessionIntent) { i.Intent.Scope.RequestID = "foreign" },
		func(i *DispatchSessionIntent) { i.Intent.Scope.Workspace = t.TempDir() },
		func(i *DispatchSessionIntent) { i.ExpectedIdentity = "" },
		func(i *DispatchSessionIntent) { i.CorrelationKey = "\n" },
		func(i *DispatchSessionIntent) { i.Purpose = "provider-admin" },
		func(i *DispatchSessionIntent) { i.NativeRole = "reader/../writer" },
		func(i *DispatchSessionIntent) { i.ResultWorkflow = "../foreign.yml" },
	} {
		changed := i
		mutate(&changed)
		if _, err = b.handle(t.Context(), dispatchProtocolCall(t, "lookup_session", changed)); err == nil {
			t.Fatal("unsupported authority accepted", changed)
		}
	}
	if _, err = b.handle(t.Context(), dispatchProtocolCall(t, "answer_gate", map[string]any{})); err == nil {
		t.Fatal("gate answer authority was added")
	}
}

func TestDispatcherSessionReadRejectsForeignResultAndGateBindings(t *testing.T) {
	i, request := dispatchSessionFixture(t)
	ops := DispatcherOperations{
		SessionResult: func(context.Context, DispatchSessionRead) (*workflows.DispatchSessionResult, error) {
			return &workflows.DispatchSessionResult{Version: 1, Session: sessionFixtureProjection(i), PlanIdentity: i.ExpectedIdentity, Ready: true, Structured: json.RawMessage(`{"verdict":"accepted"}`)}, nil
		},
		ReadGates: func(context.Context, DispatchSessionRead) (*workflows.DispatchGateProjection, error) {
			return &workflows.DispatchGateProjection{Version: 1, Session: sessionFixtureProjection(i), PlanIdentity: i.ExpectedIdentity, Gates: []workflows.ExternalInputGate{{OriginID: strings.Repeat("b", 32), RunID: strings.Repeat("b", 32)}}}, nil
		},
	}
	b, err := newDispatcherBridge(i.Intent.Scope, request, ops)
	if err != nil {
		t.Fatal(err)
	}
	read := DispatchSessionRead{Session: i, RunID: strings.Repeat("a", 32)}
	raw, err := b.handle(t.Context(), dispatchProtocolCall(t, "session_result", read))
	if err != nil {
		t.Fatal(err)
	}
	var result workflows.DispatchSessionResult
	if err = json.Unmarshal(raw, &result); err != nil || !result.Ready || !workflows.JSONValuesEqual(result.Structured, json.RawMessage(`{"verdict":"accepted"}`)) {
		t.Fatal("protocol structured result changed", string(raw), err)
	}
	read.RunID = strings.Repeat("b", 32)
	if _, err = b.handle(t.Context(), dispatchProtocolCall(t, "session_result", read)); err == nil {
		t.Fatal("foreign result run accepted")
	}
	read.RunID = strings.Repeat("a", 32)
	if _, err = b.handle(t.Context(), dispatchProtocolCall(t, "read_gates", read)); err == nil {
		t.Fatal("foreign gate origin accepted")
	}
	read.Session.CorrelationKey = "different-assignment"
	if _, err = b.handle(t.Context(), dispatchProtocolCall(t, "session_result", read)); err == nil {
		t.Fatal("foreign correlation accepted")
	}
}

func TestDispatcherSessionUncertainSendPersistsAcrossReopen(t *testing.T) {
	i, request := dispatchSessionFixture(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sent := 0
	ops := DispatcherOperations{
		LookupSession: func(context.Context, DispatchSessionIntent) (*workflows.DispatchProjection, error) {
			return nil, sql.ErrNoRows
		},
		StartSession: func(_ context.Context, i DispatchSessionIntent) (*workflows.DispatchProjection, error) {
			if err := ReserveDispatchSessionStart(dir, "transport", i); err != nil {
				return nil, err
			}
			sent++
			return nil, errors.New("unknown transport outcome before acknowledgement")
		},
	}
	for n := 0; n < 2; n++ {
		b, err := newDispatcherBridge(i.Intent.Scope, request, ops)
		if err != nil {
			t.Fatal(err)
		}
		missing, err := b.handle(t.Context(), dispatchProtocolCall(t, "lookup_session", i))
		if err != nil || string(missing) != `{"found":false}` {
			t.Fatal(string(missing), err)
		}
		if _, err = b.handle(t.Context(), dispatchProtocolCall(t, "start_session", i)); !errors.Is(err, errDispatchUncertain) {
			t.Fatal("uncertain outcome lost", err)
		}
	}
	if sent != 1 {
		t.Fatal("reopen dispatched another uncertain start", sent)
	}
	changed := i
	changed.Intent.Inputs = map[string]any{"changed": true}
	if err := ReserveDispatchSessionStart(dir, "transport", changed); err == nil || errors.Is(err, errDispatchUncertain) {
		t.Fatal("changed key content did not conflict", err)
	}
	// Partial/corrupt records and symlink substitutions never authorize a retry.
	receipt := filepath.Join(dir, "dispatcher-starts", "transport", i.Provenance().AdmissionRequestID()+".receipt")
	if err := os.WriteFile(receipt, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := ReserveDispatchSessionStart(dir, "transport", i); err == nil {
		t.Fatal("partial receipt authorized retry")
	}
}

func TestDispatcherSessionNativeRoleRetainedAndReceiptBinding(t *testing.T) {
	i, _ := dispatchSessionFixture(t)
	raw, err := json.Marshal(i)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "native_role") {
		t.Fatal("omitted selector changed legacy intent", string(raw))
	}
	i.NativeRole = "configured_reader"
	if err = i.Validate(true); err != nil {
		t.Fatal(err)
	}
	p := sessionFixtureProjection(i)
	b := &dispatcherBridge{scope: i.Intent.Scope}
	if err = b.retainedSession(p, i); err != nil {
		t.Fatal(err)
	}
	changed := i
	changed.NativeRole = "configured_writer"
	if err = b.retainedSession(p, changed); err == nil {
		t.Fatal("different role accepted original projection")
	}
	dir := t.TempDir()
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = ReserveDispatchSessionStart(dir, "transport", i); err != nil {
		t.Fatal(err)
	}
	if err = ReserveDispatchSessionStart(dir, "transport", changed); err == nil || errors.Is(err, errDispatchUncertain) {
		t.Fatal("changed role did not conflict with original one-shot receipt", err)
	}
	if err = ReserveDispatchSessionStart(dir, "transport", i); !errors.Is(err, errDispatchUncertain) {
		t.Fatal("original role lost uncertain hold", err)
	}
}
