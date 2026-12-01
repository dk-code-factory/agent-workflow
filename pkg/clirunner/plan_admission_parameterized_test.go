package clirunner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func consumerPlanFixture(t *testing.T, entry string) PlanAdmissionRequest {
	t.Helper()
	request := nativePlanFixture()
	request.InputsClassification = "nonsecret"
	request.Inputs = map[string]any{"prompt": "Explain the admitted configuration and literal ${{ needs.private.outputs.value }}", "input": map[string]any{"sequence": json.Number("9007199254740993"), "nested": map[string]any{"enabled": true}}}
	request.Workflow = "workflows/" + entry
	for _, name := range []string{entry, "validator/configuration-validator.yaml", "agents/configuration.yaml"} {
		data, err := os.ReadFile(filepath.Join("testdata", "captured-consumer", name))
		if err != nil {
			t.Fatal(err)
		}
		request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: "workflows/" + name, Mode: 0644, Data: data}})
	}
	return request
}

func TestInspectPlanUnchangedConsumerLeavesResolveEffectiveControls(t *testing.T) {
	for _, entry := range []string{"assess-validate.yml", "configure-explain.yml"} {
		t.Run(entry, func(t *testing.T) {
			request := consumerPlanFixture(t, entry)
			report := inspectTestPlan(t, request)
			if !report.Admitted || !report.Bound || report.Pending || len(report.Occurrences) != 1 {
				t.Fatal(report)
			}
			occurrence := report.Occurrences[0]
			if occurrence.Model != "reader-model" || occurrence.ControlsDigest == "" || occurrence.Workspace != request.Workspace || report.SelectedRole != "reader" || report.SelectedRuntime != "claude-sdk@"+ClaudeSDKVersion {
				t.Fatal(report)
			}
			expectedTurns := 32
			if entry == "configure-explain.yml" {
				expectedTurns = 8
			}
			if occurrence.Turns != expectedTurns {
				t.Fatal(occurrence)
			}
			encoded, _ := json.Marshal(report)
			if strings.Contains(string(encoded), request.Inputs["prompt"].(string)) || strings.Contains(string(encoded), "9007199254740993") {
				t.Fatal("derived assignment leaked in report", string(encoded))
			}
			if entry == "configure-explain.yml" {
				request.Inputs["model"], request.Inputs["turns"] = "override-model", json.Number("4.0")
				override := inspectTestPlan(t, request)
				if !override.Admitted || override.Occurrences[0].Model != "override-model" || override.Occurrences[0].Turns != 4 || override.Identity == report.Identity {
					t.Fatal(override)
				}
				request.Inputs["turns"] = json.Number("4.5")
				if invalid := inspectTestPlan(t, request); invalid.Admitted || invalid.Bound {
					t.Fatal(invalid)
				}
			}
		})
	}
}

func TestInspectPlanRuntimeSelectionPrecedesCatalogAdmission(t *testing.T) {
	request := nativePlanFixture()
	request.Workflow = "workflows/absent.yml"
	report := inspectTestPlan(t, request)
	if report.SelectedRole != "reader" || report.SelectedRuntime != "claude-sdk@"+ClaudeSDKVersion || report.Bound || report.Identity != "" {
		t.Fatal(report)
	}
	runtime := inspectPlanSelection(t.Context(), request, testPlanBuild(), true)
	if runtime.SelectedRole != "reader" || runtime.Bound || runtime.Admitted || len(runtime.Occurrences) != 0 {
		t.Fatal(runtime)
	}
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "agent-runtime: reader", "agent-runtime: writer", 1) })
	other := inspectPlanSelection(t.Context(), request, testPlanBuild(), true)
	if other.SelectedRole != "writer" || other.Roles[1].Identity == runtime.Roles[1].Identity {
		t.Fatal(other)
	}
}

func TestInspectPlanEnvelopePendingDoesNotAdmitRuntimeBranches(t *testing.T) {
	request := consumerPlanFixture(t, "configure-explain.yml")
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
	replacePlanSource(&request, request.Workflow, func(s string) string {
		return strings.Replace(s, "model: ${{ inputs.model }}", "model: ${{ steps.previous.outputs.model }}", 1)
	})
	report := inspectTestPlan(t, request)
	if report.Admitted || !report.Bound || !report.Pending || report.Identity == "" || report.Occurrences[0].Status != "pending" || report.ExecutionAuthority != "none" {
		t.Fatal(report)
	}
	request.Envelope = nil
	if legacy := inspectTestPlan(t, request); legacy.Bound || legacy.Identity != "" {
		t.Fatal(legacy)
	}
}

func TestInspectPlanSecretMappingsRemainPendingExecutionAdmission(t *testing.T) {
	for _, mapping := range []string{"inherit", "{github_token: '${{ secrets.github_token }}'}"} {
		t.Run(mapping, func(t *testing.T) {
			request := nativePlanFixture()
			request.InputsClassification = "nonsecret"
			request.Envelope = &workflows.NativePlanEnvelope{Version: 1, SecretRefs: map[string]string{"github_token": "FIXTURE_TOKEN_REFERENCE"}}
			t.Setenv("FIXTURE_TOKEN_REFERENCE", "PRIVATE_MAPPING_VALUE_CANARY")
			replacePlanSource(&request, request.Workflow, func(string) string {
				return "on: {workflow_call: {secrets: {github_token: {required: true}}}}\njobs:\n  call:\n    uses: workflows/child.yml\n    secrets: " + mapping + "\n"
			})
			addPlanSource(&request, "workflows/child.yml", "on: {workflow_call: {secrets: {github_token: {required: true}}}}\njobs: {work: {steps: [{id: review, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect}}]}}\n")
			report := inspectTestPlan(t, request)
			if !report.Bound || !report.Pending || report.Admitted || report.ExecutionAuthority != "none" || len(report.Boundaries) != 1 || report.Boundaries[0].Kind != "secret-reference-mapping" || report.Boundaries[0].Status != "pending_execution_admission" {
				t.Fatal(report)
			}
			raw, _ := json.Marshal(report)
			if strings.Contains(string(raw), "PRIVATE_MAPPING_VALUE_CANARY") {
				t.Fatal("inspection resolved the secret mapping")
			}
		})
	}
}

func TestInspectPlanParameterizedClaudeEffortRejected(t *testing.T) {
	request := consumerPlanFixture(t, "configure-explain.yml")
	replacePlanSource(&request, "workflows/agents/configuration.yaml", func(s string) string { return s + "reasoning-effort: high\n" })
	if report := inspectTestPlan(t, request); report.Bound || report.Admitted || report.Occurrences[0].Reason != "unsupported_catalog_member_controls" {
		t.Fatal(report)
	}
}

func TestNativeOccurrenceControlsAgreeWithInspectedDefaults(t *testing.T) {
	request := consumerPlanFixture(t, "configure-explain.yml")
	report := inspectTestPlan(t, request)
	capture, err := workflows.CaptureNativePlan(t.Context(), request.Sources, workflows.NativePlanSelection{Classification: request.InputsClassification, Workspace: request.Workspace, Inputs: request.Inputs})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, code := loadCapturedConfig(t.Context(), request, capture)
	if code != "" {
		t.Fatal(code)
	}
	plan, err := capture.Inspect(t.Context(), request.Workflow)
	if err != nil {
		t.Fatal(err)
	}
	task := plan.Tasks[0]
	role := cfg.Agents[cfg.NativeRole()]
	role.Workspace = request.Workspace
	actual, err := admitNativeOccurrenceControls(cfg.NativeRole(), role, workflows.AgentRequest{AgentID: cfg.NativeRole(), Definition: task.Definition, Prompt: request.Inputs["prompt"].(string), Input: request.Inputs["input"], Model: task.Model, Turns: task.Turns, Output: task.Output, Workspace: request.Workspace})
	if err != nil || actual.Model != report.Occurrences[0].Model || actual.Turns != report.Occurrences[0].Turns {
		t.Fatal(actual, err, report)
	}
	actual.Workspace = "/outside"
	if _, err = admitNativeOccurrenceControls(cfg.NativeRole(), role, actual); err == nil {
		t.Fatal("workspace escape admitted")
	}
}

func TestInspectPlanEngineBrokerRoleGrantsAreIndependent(t *testing.T) {
	request := nativePlanFixture()
	request.InputsClassification = "nonsecret"
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
	replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string { return strings.Replace(s, "tool-policy: read-only\n", "", 1) })
	replacePlanSource(&request, request.Config, func(s string) string {
		s = strings.Replace(s, "tools: [Read, Bash]", "tools: [Read]\n    mcp-grants: [{server: engine, tool: worker_status}]", 1)
		return strings.Replace(s, "tools: [Write]", "tools: [Write]\n    mcp-grants: [{server: engine, tool: worker_send}]", 1)
	})
	first := inspectTestPlan(t, request)
	if !first.Bound || !first.Admitted || len(first.Occurrences[0].BrokerGrants) != 1 || first.Occurrences[0].BrokerGrants[0].Tool != "worker_status" {
		t.Fatal(first)
	}
	replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "agent-runtime: reader", "agent-runtime: writer", 1) })
	second := inspectTestPlan(t, request)
	if !second.Bound || !second.Admitted || second.Identity == first.Identity || second.Occurrences[0].RoleIdentity == first.Occurrences[0].RoleIdentity || len(second.Occurrences[0].BrokerGrants) != 1 || second.Occurrences[0].BrokerGrants[0].Tool != "worker_send" {
		t.Fatal(second)
	}
	capture, err := workflows.CaptureNativePlan(t.Context(), request.Sources, workflows.NativePlanSelection{Classification: "nonsecret", Workspace: request.Workspace, Envelope: request.Envelope})
	if err != nil {
		t.Fatal(err)
	}
	c := &capturedPlan{request: request, sources: capture}
	cfg, err := c.projectedRoleConfig()
	if err != nil {
		t.Fatal(err)
	}
	actual, err := (&Runner{Config: cfg}).discoverMCP(t.Context())
	if err != nil || !workflows.JSONValuesEqual(actual, cfg.ToolCatalog) || len(cfg.ToolCatalog) != 2 {
		t.Fatal("pure catalog diverged from shared engine catalog", actual, cfg.ToolCatalog, err)
	}
}

func TestActualRuntimeSelectionRejectsChangedConfigBeforeGraphAdmission(t *testing.T) {
	request := nativePlanFixture()
	request.Workflow = "workflows/absent.yml"
	sources, err := workflows.CaptureNativePlan(t.Context(), request.Sources, workflows.NativePlanSelection{})
	if err != nil {
		t.Fatal(err)
	}
	c := &capturedPlan{request: request, sources: sources}
	cfg, err := c.executionConfig()
	if err != nil {
		t.Fatal(err)
	}
	runner := &Runner{Config: cfg, Workspace: request.Workspace}
	report := runner.InspectPlanRuntime(t.Context(), request)
	if report.SelectionBinding != "actual-configured-runner" || report.SelectedRole != "reader" || report.Bound || report.Identity != "" {
		t.Fatal(report)
	}
	changed := runner.Config.Agents["reader"]
	changed.Tools = []string{"Write"}
	runner.Config.Agents["reader"] = changed
	report = runner.InspectPlanRuntime(t.Context(), request)
	if report.SelectionBinding != "unverified" || report.SelectedRole != "" || len(report.Roles) != 0 {
		t.Fatal("changed actual grants described as admitted selection", report)
	}
}

func TestInspectPlanParameterizedPromptConstructionBudget(t *testing.T) {
	request := consumerPlanFixture(t, "configure-explain.yml")
	request.Inputs["prompt"] = strings.Repeat("x", 512<<10)
	replacePlanSource(&request, request.Workflow, func(s string) string {
		return strings.Replace(s, "prompt: ${{ inputs.prompt }}", "prompt: "+strings.Repeat("${{ inputs.prompt }}", 80), 1)
	})
	report := inspectTestPlan(t, request)
	if report.Bound || report.Identity != "" || report.Occurrences[0].Reason != "input_materialization_limit" {
		t.Fatal(report)
	}
}

func TestInspectPlanPendingControlsCannotHideResolvableSiblingBudgets(t *testing.T) {
	for _, pending := range []string{"model", "prompt"} {
		t.Run(pending, func(t *testing.T) {
			request := consumerPlanFixture(t, "configure-explain.yml")
			request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
			request.Inputs["prompt"] = strings.Repeat("x", 512<<10)
			replacePlanSource(&request, request.Workflow, func(s string) string {
				if pending == "model" {
					s = strings.Replace(s, "model: ${{ inputs.model }}", "model: ${{ steps.previous.outputs.model }}", 1)
					return strings.Replace(s, "prompt: ${{ inputs.prompt }}", "prompt: "+strings.Repeat("${{ inputs.prompt }}", 80), 1)
				}
				s = strings.Replace(s, "prompt: ${{ inputs.prompt }}", "prompt: ${{ steps.previous.outputs.prompt }}", 1)
				return strings.Replace(s, "input: ${{ inputs.input }}", "input: {expanded: '"+strings.Repeat("${{ inputs.prompt }}", 80)+"'}", 1)
			})
			for inspection := 0; inspection < 12; inspection++ {
				report := inspectTestPlan(t, request)
				if report.Bound || report.Admitted || report.Pending || report.Identity != "" || len(report.Occurrences) != 1 || report.Occurrences[0].Reason != "input_materialization_limit" {
					t.Fatal("pending control hid an over-budget resolvable sibling", inspection, report)
				}
			}
			// The same unresolved control stays explicitly pending when the
			// independently resolvable sibling fits the shared request allowance.
			request.Inputs["prompt"] = "small supplied input"
			first := inspectTestPlan(t, request)
			if !first.Bound || !first.Pending || first.Admitted {
				t.Fatal(first)
			}
			for inspection := 0; inspection < 4; inspection++ {
				report := inspectTestPlan(t, request)
				if report.Identity != first.Identity || !report.Bound || !report.Pending || report.Admitted {
					t.Fatal("unchanged pending evidence was unstable", report)
				}
			}
		})
	}
}

func TestInspectPlanPendingControlsRetainRequestWideBudget(t *testing.T) {
	request := consumerPlanFixture(t, "configure-explain.yml")
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
	request.Inputs["prompt"] = strings.Repeat("x", 512<<10)
	replacePlanSource(&request, request.Workflow, func(s string) string {
		// Each known prompt must fit the ordinary 1 MiB provider bound; only
		// their combined work exceeds the request-wide construction allowance.
		step := "\n      uses: agent/run\n      with:\n        agent: agents/configuration.yaml\n        model: ${{ steps.previous.outputs.model }}\n        prompt: ${{ inputs.prompt }}\n"
		var source strings.Builder
		source.WriteString(strings.Split(s, "\njobs:")[0] + "\njobs:\n  work:\n    steps:\n")
		for i := 0; i < 80; i++ {
			fmt.Fprintf(&source, "    - id: task%d%s", i, step)
		}
		return source.String()
	})
	for inspection := 0; inspection < 4; inspection++ {
		report := inspectTestPlan(t, request)
		if report.Bound || report.Identity != "" || len(report.Occurrences) != 80 || report.Occurrences[0].Status != "pending" || report.Occurrences[79].Reason != "input_materialization_limit" {
			t.Fatal("pending occurrence reset or bypassed the shared construction allowance", inspection, report)
		}
	}
}

func TestInspectPlanParameterizedEnvelopeHasNoRuntimeEffects(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "started")
	command := filepath.Join(root, "must-not-run")
	if err := os.WriteFile(command, []byte("#!/bin/sh\n/usr/bin/touch '"+marker+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	t.Setenv("TOKEN_REFERENCE", "PARAMETERIZED_ENV_SECRET_CANARY")
	t.Setenv("PATH", root)
	for _, failure := range []bool{false, true} {
		request := consumerPlanFixture(t, "configure-explain.yml")
		request.Workspace = root
		request.Envelope = &workflows.NativePlanEnvelope{Version: 1}
		replacePlanSource(&request, request.Config, func(s string) string {
			s = strings.ReplaceAll(s, "    model:", "    command: "+command+"\n    model:")
			return strings.ReplaceAll(s, "mode: native,", "mode: gateway, endpoint: '"+server.URL+"',")
		})
		if failure {
			request.Inputs["turns"] = json.Number("4.5")
		}
		report := inspectTestPlan(t, request)
		if report.Bound == failure || calls.Load() != 0 {
			t.Fatal(report, calls.Load())
		}
		encoded, _ := json.Marshal(report)
		if strings.Contains(string(encoded), "PARAMETERIZED_ENV_SECRET_CANARY") {
			t.Fatal("secret read into evidence")
		}
		for _, name := range []string{marker, filepath.Join(root, ".agent-workflow")} {
			if _, err := os.Lstat(name); !os.IsNotExist(err) {
				t.Fatal("inspection created process or state", name, err)
			}
		}
	}
}
