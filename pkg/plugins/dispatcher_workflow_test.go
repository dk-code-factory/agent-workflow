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

func TestDispatcherWorkflowScopeAndUncertainStart(t *testing.T) {
	intent, request := dispatchProtocolFixture(t)
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	i := workflow.BoundIntent()
	if err := i.Validate(true); err != nil || i.Provenance().AdmissionRequestID() != intent.Scope.RequestID {
		t.Fatal("enclosing request identity changed", err)
	}
	starts := 0
	var admitted *workflows.DispatchProjection
	ops := DispatcherOperations{
		StartSession: func(_ context.Context, got DispatchSessionIntent) (*workflows.DispatchProjection, error) {
			starts++
			if got.Provenance() != i.Provenance() {
				t.Fatal("enclosing provenance changed")
			}
			admitted = sessionFixtureProjection(got)
			return nil, errors.New("lost acknowledgement")
		},
		LookupSession: func(_ context.Context, got DispatchSessionIntent) (*workflows.DispatchProjection, error) {
			if admitted == nil {
				return nil, sql.ErrNoRows
			}
			if got.Provenance() != admitted.Provenance {
				return nil, errors.New("changed binding")
			}
			return admitted, nil
		},
	}
	bridge, err := newDispatcherBridge(intent.Scope, request, ops)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "start_workflow", workflow)); !errors.Is(err, errDispatchUncertain) {
		t.Fatal("lost acknowledgement was not uncertain", err)
	}
	if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "start_workflow", workflow)); err != nil || starts != 1 {
		t.Fatal("original outcome not reconciled", err, starts)
	}
	bridge, err = newDispatcherBridge(intent.Scope, request, ops)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "lookup_workflow", workflow)); err != nil || starts != 1 {
		t.Fatal("reopen lookup sent another start", err, starts)
	}
	for _, operation := range []string{"inspect_plan_reuse_v1", "inspect_plan_pure_v1", "inspect_plan", "lookup_session", "start_session"} {
		if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, operation, i)); err == nil {
			t.Fatal("subsidiary operation accepted enclosing purpose", operation)
		}
	}
	for _, extra := range []string{"correlation_key", "purpose", "result_workflow", "result_job", "result_step", "admission_id"} {
		raw, _ := json.Marshal(workflow)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		payload[extra] = "forged"
		if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "start_workflow", payload)); err == nil {
			t.Fatal("workflow accepted caller-supplied scope field", extra)
		}
	}
	for _, mutate := range []func(*DispatchWorkflowIntent){
		func(w *DispatchWorkflowIntent) { w.ExpectedIdentity = "" },
		func(w *DispatchWorkflowIntent) { w.ExpectedPureIdentity = "" },
		func(w *DispatchWorkflowIntent) { w.Intent.Scope.RequestID = "foreign" },
		func(w *DispatchWorkflowIntent) { w.Intent.Scope.Workspace = t.TempDir() },
	} {
		changed := workflow
		mutate(&changed)
		if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "start_workflow", changed)); err == nil {
			t.Fatal("changed enclosing binding accepted")
		}
	}
	if starts != 1 {
		t.Fatal("rejections sent another start", starts)
	}
}

func TestDispatcherWorkflowStatusRejectsForeignAndForgedLifecycle(t *testing.T) {
	intent, request := dispatchProtocolFixture(t)
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	result := &workflows.DispatchWorkflowStatus{Version: 1, Workflow: sessionFixtureProjection(workflow.BoundIntent()), PlanIdentity: workflow.ExpectedIdentity, Terminal: true, Succeeded: true}
	bridge, err := newDispatcherBridge(intent.Scope, request, DispatcherOperations{WorkflowStatus: func(context.Context, DispatchSessionRead) (*workflows.DispatchWorkflowStatus, error) {
		return result, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	read := DispatchWorkflowRead{Workflow: workflow, RunID: result.Workflow.RunID}
	if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "workflow_status", read)); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(){
		func() { result.Workflow.RunID = strings.Repeat("b", 32) },
		func() { result.Workflow.Provenance.RequestID = "foreign" },
		func() { result.PlanIdentity = strings.Repeat("d", 64) },
		func() { result.Succeeded = false },
		func() { result.Terminal = false },
	} {
		copy := *result
		projection := *result.Workflow
		result.Workflow = &projection
		mutate()
		if _, err = bridge.handle(t.Context(), dispatchProtocolCall(t, "workflow_status", read)); err == nil {
			t.Fatal("forged workflow lifecycle accepted")
		}
		*result = copy
	}
}

func TestDispatcherWorkflowReceiptUsesOriginalKeyWithoutPathAuthority(t *testing.T) {
	intent, _ := dispatchProtocolFixture(t)
	intent.Scope.RequestID = "../nested/请求 with spaces"
	workflow := DispatchWorkflowIntent{Intent: intent, ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ReserveDispatchSessionStart(dir, "transport", workflow.BoundIntent()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "dispatcher-starts", "transport"))
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "dispatch-workflow-") || len(entries[0].Name()) != len("dispatch-workflow-")+64+len(".receipt") {
		t.Fatal("request selected receipt path", entries, err)
	}
	if err := ReserveDispatchSessionStart(dir, "transport", workflow.BoundIntent()); !errors.Is(err, errDispatchUncertain) {
		t.Fatal("retained receipt allowed another send", err)
	}
	workflow.ExpectedPureIdentity = strings.Repeat("a", 64)
	if err := ReserveDispatchSessionStart(dir, "transport", workflow.BoundIntent()); err == nil || errors.Is(err, errDispatchUncertain) {
		t.Fatal("changed original receipt binding accepted", err)
	}
}

func TestDispatcherWorkflowWireRejectsAliasesAndDuplicateFields(t *testing.T) {
	for _, raw := range []string{
		`{ "Intent":{} }`,
		`{ "intent":{}, "intent":{} }`,
		`{ "intent":{"Scope":{}} }`,
		`{ "intent":{"scope":{"Request_ID":"alias"}} }`,
		`{ "intent":{"inputs":{"nested":{"same":1,"same":2}}} }`,
		`{ "intent":{}, "purpose":"workflow" }`,
	} {
		var workflow DispatchWorkflowIntent
		if err := json.Unmarshal([]byte(raw), &workflow); err == nil {
			t.Fatal("nonexact workflow wire accepted", raw)
		}
	}
	for _, raw := range []string{
		`{ "Workflow":{}, "run_id":"x" }`,
		`{ "workflow":{}, "Run_ID":"x" }`,
		`{ "workflow":{}, "run_id":"x", "run_id":"y" }`,
	} {
		var read DispatchWorkflowRead
		if err := json.Unmarshal([]byte(raw), &read); err == nil {
			t.Fatal("nonexact workflow read accepted", raw)
		}
	}
}

func TestDispatcherWorkflowConfiguredRoleRemainsInEnclosingBinding(t *testing.T) {
	intent, _ := dispatchProtocolFixture(t)
	workflow := DispatchWorkflowIntent{Intent: intent, NativeRole: "review", ExpectedIdentity: strings.Repeat("e", 64), ExpectedPureIdentity: strings.Repeat("f", 64)}
	bound := workflow.BoundIntent()
	if err := bound.Validate(true); err != nil {
		t.Fatal(err)
	}
	roundTrip, err := bound.WorkflowIntent()
	if err != nil || roundTrip.NativeRole != "review" || bound.Provenance().NativeRole != "review" || bound.Provenance().AdmissionRequestID() != intent.Scope.RequestID {
		t.Fatal("selected role escaped original enclosing binding", roundTrip, err)
	}
	raw := intent.Scope.Provenance()
	raw.NativeRole = "review"
	if err := raw.Validate(intent.Scope.Skill); err == nil {
		t.Fatal("ordinary provenance acquired role selection")
	}
	for _, role := range []string{"../review", "", strings.Repeat("x", 129)} {
		changed := workflow
		changed.NativeRole = role
		err := changed.BoundIntent().Validate(true)
		if role != "" && err == nil {
			t.Fatal("invalid selected role accepted", role)
		}
	}
}
