package clirunner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestCapturedConfigAgreesWithOrdinaryLoaderAndOwnsInstructions(t *testing.T) {
	request := nativePlanFixture()
	request.Workspace = t.TempDir()
	replacePlanSource(&request, request.Config, func(s string) string {
		return "execution: {mode: local}\ncontroller: {temporary-directory: scratch}\n" + strings.Replace(s, "instructions: [role.md]", "instructions: [role.md, role.md]\n    workspace: task-root", 1)
	})
	for _, source := range request.Sources {
		name := filepath.Join(request.Workspace, source.Input.Path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, source.Input.Data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ordinary, err := LoadConfig(filepath.Join(request.Workspace, request.Config))
	if err != nil {
		t.Fatal(err)
	}
	sources, err := workflows.CaptureNativePlan(t.Context(), request.Sources)
	if err != nil {
		t.Fatal(err)
	}
	capture := &capturedPlan{request: request, sources: sources} // Config-only, no admission/engine assertion.
	if err := os.RemoveAll(request.Workspace); err != nil {
		t.Fatal(err)
	}
	cfg, err := capture.executionConfig()
	if err != nil || !reflect.DeepEqual(cfg, ordinary) {
		t.Fatal("captured configuration diverged", cfg, ordinary, err)
	}
	if cfg.Agents["reader"].InstructionText != "Captured role instructions.\n\nCaptured role instructions.\n\n" || cfg.Agents["reader"].Execution.Mode != "local" || cfg.Agents["writer"].Model != "writer-model" {
		t.Fatal("instruction order/inheritance/role isolation changed", cfg)
	}
	agent := cfg.Agents["reader"]
	agent.Tools[0] = "Write"
	cfg.Agents["reader"] = agent
	again, err := capture.executionConfig()
	if err != nil || !reflect.DeepEqual(again, ordinary) {
		t.Fatal("returned config mutated retained source", again, err)
	}
}

func TestCapturedConfigRefusesMissingInstructionAndUnsafeEndpointWithoutHostFallback(t *testing.T) {
	for _, variant := range []string{"missing", "oversize", "endpoint", "inheritance-endpoint", "managed", "invalid"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			request.Workspace = filepath.Join(t.TempDir(), "never-created")
			switch variant {
			case "missing":
				replacePlanSource(&request, request.Config, func(s string) string { return strings.Replace(s, "role.md", "HOST_SECRET_CANARY", 1) })
			case "oversize":
				replacePlanSource(&request, "role.md", func(string) string { return strings.Repeat("x", (1<<20)+1) })
			case "endpoint":
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "mode: native,", "mode: native, endpoint: 'https://user:HOST_SECRET_CANARY@example.invalid',", 1)
				})
			case "inheritance-endpoint":
				replacePlanSource(&request, request.Config, func(s string) string {
					return "execution: {cleanup: strict}\n" + strings.Replace(s, "authentication: {mode: native,", "execution: {cleanup: best-effort}\n    authentication: {mode: native, endpoint: 'https://user:HOST_SECRET_CANARY@example.invalid',", 1)
				})
			case "managed":
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "provider: claude-sdk", "provider: claude-sdk\n    managed-build: {manifest: HOST_SECRET_CANARY}", 1)
				})
			case "invalid":
				replacePlanSource(&request, request.Config, func(string) string { return "HOST_SECRET_CANARY: true" })
			}
			sources, err := workflows.CaptureNativePlan(t.Context(), request.Sources)
			if err != nil {
				t.Fatal(err)
			}
			_, _, code := loadCapturedConfig(t.Context(), request, sources)
			if code == "" || strings.Contains(code, "HOST_SECRET_CANARY") {
				t.Fatal("unsafe/incomplete config admitted or echoed", code)
			}
			if variant == "inheritance-endpoint" && code != "invalid_execution_inheritance" {
				t.Fatal("endpoint check preceded inheritance refusal", code)
			}
			if variant == "inheritance-endpoint" && !reflect.DeepEqual(InspectPlan(t.Context(), request).Diagnostics, []string{"invalid_execution_inheritance"}) {
				t.Fatal("public inspection changed combined-invalid diagnostic")
			}
			if _, err := os.Stat(request.Workspace); !os.IsNotExist(err) {
				t.Fatal("capture created workspace", err)
			}
		})
	}
}

func TestPlanCaptureUsesActualEngineAndRefusesUnrecordedAuthority(t *testing.T) {
	build := buildinfo.Metadata()
	if managedHex(build["commit"], 40) && managedHex(build["source_fingerprint"], 64) && build["dirty"] == "false" {
		t.Skip("inverse lane requires an actual uninjected/unrecorded build")
	}
	if capture, err := capturePlan(t.Context(), selectedSkillPlanFixture()); err == nil || capture != nil {
		t.Fatal("unknown/dirty actual engine created a capture", capture, err)
	}
	record := planCaptureRecord{Version: 1, Policy: planPolicyRevision, Build: buildinfo.Metadata(), Request: nativePlanFixture(), Identity: strings.Repeat("a", 64)}
	if capture, err := restorePlanCapture(t.Context(), record); err == nil || capture != nil {
		t.Fatal("retained identity asserted admission", capture, err)
	}
}

// Must PASS, not SKIP, with the actual reviewed clean commit/fingerprint at
// later controlled compilation. No test setter or synthetic engine success.
func TestPlanCaptureRecordedEngineRoundTripAndMutationRefusals(t *testing.T) {
	build := buildinfo.Metadata()
	if !managedHex(build["commit"], 40) || !managedHex(build["source_fingerprint"], 64) || build["dirty"] != "false" {
		t.Skip("requires actual reviewed recorded clean engine")
	}
	request := reusableCatalogPlanFixture()
	request.Workspace = filepath.Join(t.TempDir(), "absent-captured-workspace")
	t.Setenv("TOKEN_REFERENCE", "ENV_SECRET_CANARY")
	t.Setenv("PATH", "")
	capture, err := capturePlan(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	before := capture.record()
	report := InspectPlan(t.Context(), before.Request)
	if !report.Admitted || capture.identity != report.Identity || len(report.Occurrences) != 4 || report.Occurrences[0].Role != "reader" || report.Occurrences[0].SelectedSkill == nil || report.Occurrences[0].Model != "review-model" || !reflect.DeepEqual(report.Occurrences[0].NativeTools, []string{"Read"}) || report.Occurrences[2].SelectedSkill == nil || report.Occurrences[2].SelectedSkill.Binding.Name != "alternate" || report.Occurrences[2].Model != "alternate-model" || !reflect.DeepEqual(capture.build, buildinfo.Metadata()) {
		t.Fatal("capture differs from actual admitted sources/role/skills/engine", report)
	}
	request.Sources[0].Input.Data[0] = '!'
	request.Inputs["subject"] = "mutated"
	view := capture.record()
	view.Build["commit"] = "mutated"
	view.Request.Sources[0].Input.Data[0] = '!'
	view.Request.Inputs["subject"] = "mutated"
	if !reflect.DeepEqual(before, capture.record()) {
		t.Fatal("caller mutated retained capture")
	}
	restored, err := restorePlanCapture(t.Context(), before)
	if err != nil || !reflect.DeepEqual(before, restored.record()) {
		t.Fatal("actual engine capture did not round trip", err)
	}
	for _, change := range []string{"version", "policy", "engine", "identity", "workflow", "config", "definition", "instruction", "sdk", "skill", "mode", "input", "selection", "secret"} {
		t.Run(change, func(t *testing.T) {
			record := capture.record()
			switch change {
			case "version":
				record.Version++
			case "policy":
				record.Policy = "client-policy"
			case "engine":
				record.Build["source_fingerprint"] = strings.Repeat("0", 64)
			case "identity":
				record.Identity = strings.Repeat("0", 64)
			case "workflow":
				replacePlanSource(&record.Request, record.Request.Workflow, func(s string) string { return s + "\n" })
			case "config":
				replacePlanSource(&record.Request, record.Request.Config, func(s string) string { return strings.Replace(s, "reader-model", "new-model", 1) })
			case "definition":
				replacePlanSource(&record.Request, "workflows/sub/reviewer.yaml", func(s string) string { return s + "\n" })
			case "instruction":
				replacePlanSource(&record.Request, "role.md", func(s string) string { return s + "Changed\n" })
			case "sdk":
				replacePlanSource(&record.Request, "bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json", func(string) string { return "{}" })
			case "skill":
				replacePlanSource(&record.Request, "captures/review/note.txt", func(s string) string { return s + "Changed\n" })
			case "mode":
				record.Request.Sources[0].Input.Mode = 0755
			case "input":
				record.Request.Inputs["subject"] = "new subject"
			case "selection":
				record.Request.Skills[0].Prefix = "captures/alternate"
			case "secret":
				record.Request.Sources[0].Classification = "secret"
			}
			if got, err := restorePlanCapture(t.Context(), record); err == nil || got != nil || strings.Contains(err.Error(), "ENV_SECRET_CANARY") {
				t.Fatal("changed identity restored or error leaked", change, got, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := restorePlanCapture(ctx, before); err == nil || got != nil {
		t.Fatal("canceled capture restored", got, err)
	}
	if _, err := os.Stat(request.Workspace); !os.IsNotExist(err) {
		t.Fatal("capture initialized execution workspace", err)
	}
}
