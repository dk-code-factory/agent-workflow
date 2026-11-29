package clirunner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func structuralRuntimeFixture(profile string) (PlanAdmissionRequest, Agent) {
	request := nativePlanFixture()
	role := Agent{Provider: "claude-sdk", Model: "reader-model", Tools: []string{"Read", "Bash"}}
	if profile != "claude-read-only" {
		replacePlanSource(&request, "workflows/reviewer.yaml", func(s string) string {
			return strings.Replace(s, "tool-policy: read-only\n", "", 1)
		})
	}
	if profile == "codex-default-empty-policy" {
		role.Provider, role.Tools = "codex-app-server", nil
		replacePlanSource(&request, request.Config, func(string) string {
			return "agent-runtime: reader\nagents:\n  reader:\n    provider: codex-app-server\n    model: reader-model\n    instructions: [role.md]\n    authentication: {mode: native}\n"
		})
	}
	return request, role
}

func setPlanRuntimeCapture(request *PlanAdmissionRequest, capture string) {
	const metadata = "bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json"
	if capture == "missing-metadata" || capture == "bridge-only" {
		sources := request.Sources[:0]
		for _, source := range request.Sources {
			if source.Input.Path != metadata && (capture != "missing-metadata" || source.Input.Path != "bridge/bridge.mjs") {
				sources = append(sources, source)
			}
		}
		request.Sources = sources
	} else if capture == "malformed-metadata" {
		replacePlanSource(request, metadata, func(string) string { return "{" })
	} else if capture == "wrong-version" {
		replacePlanSource(request, metadata, func(string) string { return `{"version":"unknown"}` })
	}
}

func assertPlanMatchesPureNativeControls(t *testing.T, request PlanAdmissionRequest, role Agent, report PlanAdmissionReport) {
	t.Helper()
	plan, err := workflows.InspectNativePlan(t.Context(), request.Sources, request.Workflow)
	if err != nil || len(plan.Tasks) != 1 {
		t.Fatal("captured task was not structurally resolved", plan, err)
	}
	definition, err := admitNativeTaskControls(role, plan.Tasks[0].Definition)
	if err != nil {
		t.Fatal("shared pure controls rejected the fixture", err)
	}
	occurrence := report.Occurrences[0]
	if occurrence.Model != definition.Model || occurrence.DefinitionDigest != planDigest(definition.Bytes) || !reflect.DeepEqual(occurrence.NativePolicy, definition.NativePolicy) {
		t.Fatal("inspection disagreed with shared native controls", occurrence, definition)
	}
}

func TestInspectPlanStructuralRuntimeEvidenceSeparation(t *testing.T) {
	for _, profile := range []string{"claude-default-empty-policy", "codex-default-empty-policy", "claude-read-only"} {
		for _, capture := range []string{"missing-metadata", "matching-metadata", "malformed-metadata", "wrong-version", "bridge-only"} {
			t.Run(profile+"/"+capture, func(t *testing.T) {
				request, role := structuralRuntimeFixture(profile)
				baseline := inspectTestPlan(t, request)
				assertPlanRuntimeUnverified(t, baseline)
				setPlanRuntimeCapture(&request, capture)
				before, _ := json.Marshal(request)
				report := inspectTestPlan(t, request)
				assertPlanRuntimeUnverified(t, report)
				assertPlanMatchesPureNativeControls(t, request, role, report)
				if capture == "matching-metadata" {
					if report.Identity != baseline.Identity {
						t.Fatal("unchanged capture changed identity", report, baseline)
					}
				} else if report.Identity == baseline.Identity || report.Roles[0].Identity == baseline.Roles[0].Identity {
					t.Fatal("changed runtime captures retained plan or role identity", report, baseline)
				}
				after, _ := json.Marshal(request)
				if string(before) != string(after) {
					t.Fatal("inspection mutated captured source bytes")
				}
			})
		}
	}
}

func TestInspectPlanStructuralProfilesDoNotProbePrerequisites(t *testing.T) {
	for _, profile := range []string{"claude-default-empty-policy", "codex-default-empty-policy", "claude-read-only"} {
		for _, credential := range []string{"empty", "canary"} {
			t.Run(profile+"/"+credential, func(t *testing.T) {
				root := t.TempDir()
				command := filepath.Join(root, "unavailable-command")
				t.Setenv("PATH", root)
				value := ""
				if credential == "canary" {
					value = "ENV_SECRET_CANARY_191_RUNTIME"
				}
				t.Setenv("TOKEN_REFERENCE", value)
				request, role := structuralRuntimeFixture(profile)
				request.Workspace = root
				setPlanRuntimeCapture(&request, "missing-metadata")
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.ReplaceAll(s, "    model:", "    command: "+command+"\n    model:")
				})
				report := inspectTestPlan(t, request)
				assertPlanRuntimeUnverified(t, report)
				assertPlanMatchesPureNativeControls(t, request, role, report)
				encoded, _ := json.Marshal(report)
				if strings.Contains(string(encoded), "ENV_SECRET_CANARY_191_RUNTIME") {
					t.Fatal("inspection read a credential value")
				}
				entries, err := os.ReadDir(root)
				if err != nil || len(entries) != 0 {
					t.Fatal("inspection created files or runtime state", entries, err)
				}
			})
		}
	}
}
