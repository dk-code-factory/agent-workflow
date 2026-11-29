package clirunner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestInspectPlanBindsConfigSelectorAndResolvedRole(t *testing.T) {
	for _, variant := range []string{"different-instructions", "identical-instructions"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			var config []byte
			for _, source := range request.Sources {
				if source.Input.Path == request.Config {
					config = source.Input.Data
				}
			}
			for _, dir := range []string{"a", "b"} {
				text := "Captured instruction A."
				if dir == "b" && variant == "different-instructions" {
					text = "Captured instruction B."
				}
				request.Sources = append(request.Sources,
					PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: dir + "/agents.yml", Mode: 0644, Data: append([]byte(nil), config...)}},
					PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: dir + "/role.md", Mode: 0644, Data: []byte(text)}},
				)
			}
			request.Config = "a/agents.yml"
			first := inspectTestPlan(t, request)
			request.Config = "b/agents.yml"
			second := inspectTestPlan(t, request)
			assertPlanRuntimeUnverified(t, first)
			assertPlanRuntimeUnverified(t, second)
			if first.ConfigDigest != second.ConfigDigest || !reflect.DeepEqual(first.Sources, second.Sources) || first.Identity == second.Identity {
				t.Fatal("selector did not distinguish equal config bytes in the same capture", first, second)
			}
			for i, role := range first.Roles {
				if role.Role != second.Roles[i].Role || role.Identity == second.Roles[i].Identity || role.Selected != second.Roles[i].Selected {
					t.Fatal("role identity lost its selected config or role isolation", role, second.Roles[i])
				}
			}
			if first.Occurrences[0].RoleIdentity != first.Roles[0].Identity || second.Occurrences[0].RoleIdentity != second.Roles[0].Identity {
				t.Fatal("occurrence borrowed another configured role identity", first, second)
			}
			cfg, err := decodeConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			role := cfg.Agents["reader"]
			role.InstructionText = "Captured instruction A.\n"
			before := planRoleIdentity(request, first.ConfigDigest, "same-manifest", "reader", role, testPlanBuild())
			role.InstructionText = "Captured instruction B.\n"
			if after := planRoleIdentity(request, first.ConfigDigest, "same-manifest", "reader", role, testPlanBuild()); after == before {
				t.Fatal("resolved instruction bytes were omitted from role identity")
			}
			encoded, _ := json.Marshal(second)
			if strings.Contains(string(encoded), "Captured instruction") {
				t.Fatal("public identity evidence echoed instruction content")
			}
		})
	}
}

func TestInspectPlanCapturedAbsoluteInstructionContainment(t *testing.T) {
	for _, tc := range []struct {
		name, workspace, config, ref string
		admitted                     bool
	}{
		{"root", "/", "agents.yml", "/role.md", true},
		{"nonroot", "/capture", "agents.yml", "/capture/role.md", true},
		{"normalized-inside", "/capture", "agents.yml", "/capture/sub/../role.md", true},
		{"root-normalized", "/", "agents.yml", "/sub/../role.md", true},
		{"relative-config", "/capture", "configs/agents.yml", "../role.md", true},
		{"outside", "/capture", "agents.yml", "/role.md", false},
		{"prefix-neighbor", "/capture", "agents.yml", "/capture-other/role.md", false},
		{"traversal-outside", "/capture", "agents.yml", "/capture/../role.md", false},
		{"workspace-directory", "/capture", "agents.yml", "/capture", false},
		{"root-directory", "/", "agents.yml", "/", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := nativePlanFixture()
			request.Workspace = tc.workspace
			replacePlanSource(&request, request.Config, func(s string) string {
				return strings.Replace(s, "instructions: [role.md]", fmt.Sprintf("instructions: [%q]", tc.ref), 1)
			})
			for i := range request.Sources {
				if request.Sources[i].Input.Path == request.Config {
					request.Sources[i].Input.Path = tc.config
				}
			}
			request.Config = tc.config
			report := inspectTestPlan(t, request)
			if tc.admitted {
				assertPlanRuntimeUnverified(t, report)
			} else if report.Admitted || report.Identity != "" || report.ConfigDigest != "" || len(report.Sources) != 0 || !reflect.DeepEqual(report.Diagnostics, []string{"missing_instruction_resource"}) {
				t.Fatal("outside or directory instruction acquired captured-source evidence", report)
			}
		})
	}
}

func TestInspectPlanStandardEngineEffectiveTurns(t *testing.T) {
	for _, ceiling := range []int{0, 100, 31} {
		for _, turns := range []int{0, 31, 32, 33} {
			t.Run(fmt.Sprintf("role-%d/turns-%d", ceiling, turns), func(t *testing.T) {
				request := nativePlanFixture()
				replacePlanSource(&request, request.Config, func(s string) string {
					return strings.Replace(s, "    model: reader-model", fmt.Sprintf("    limits: {max-turns: %d}\n    model: reader-model", ceiling), 1)
				})
				if turns != 0 {
					replacePlanSource(&request, request.Workflow, func(s string) string {
						return strings.Replace(s, "prompt: Review", fmt.Sprintf("prompt: Review, turns: %d", turns), 1)
					})
				}
				bound := workflows.EffectiveWorkerTurnCeiling(workflows.DefaultWorkerLimits().MaxTurns, ceiling)
				want, err := workflows.ResolveWorkerTurns(turns, bound)
				report := inspectTestPlan(t, request)
				if len(report.Occurrences) != 1 || report.WorkerPolicy != "standard-engine-defaults" {
					t.Fatal("standard engine policy was not explicit", report)
				}
				task := report.Occurrences[0]
				if err == nil {
					assertPlanRuntimeUnverified(t, report)
					if task.Turns != want || task.TurnCeiling != bound {
						t.Fatal("report did not bind actual defaulted/capped turns", task, want, bound)
					}
				} else if report.Admitted || report.Identity != "" || task.Status != "unadmitted" || task.Reason != "unsupported_turn_controls" || task.DefinitionDigest != "" || task.OutputDigest != "" || task.Turns != 0 || task.TurnCeiling != 0 {
					t.Fatal("over-policy turns acquired successful occurrence evidence", report)
				}
			})
		}
	}
}

func TestInspectPlanDeclaredWorkspaceScope(t *testing.T) {
	for _, tc := range []struct {
		name, role, target, want string
		admitted                 bool
	}{
		{"default", "/repo/safe", "", "/repo/safe", true},
		{"equal", "/repo/safe", "/repo/safe", "/repo/safe", true},
		{"child", "/repo/safe", "/repo/safe/child", "/repo/safe/child", true},
		{"sibling", "/repo/safe", "/repo/other", "/repo/other", false},
		{"prefix-neighbor", "/repo/safe", "/repo/safe-other", "/repo/safe-other", false},
		{"relative-child", "safe", "safe/child", "/repo/safe/child", true},
		{"relative-sibling", "safe", "other", "/repo/other", false},
		{"traversal-child", "safe", "safe/../safe/child", "/repo/safe/child", true},
		{"traversal-outside", "safe", "safe/../../other", "/other", false},
		{"default-role-child", "", "child", "/repo/child", true},
		{"default-role-outside", "", "/other", "/other", false},
		{"root-scope", "/", "/other", "/other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := nativePlanFixture()
			request.Workspace = "/repo"
			replacePlanSource(&request, request.Config, func(s string) string {
				return strings.Replace(s, "    model: reader-model", fmt.Sprintf("    workspace: %q\n    model: reader-model", tc.role), 1)
			})
			if tc.target != "" {
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "prompt: Review", fmt.Sprintf("prompt: Review, workspace: %q", tc.target), 1)
				})
			}
			report := inspectTestPlan(t, request)
			if len(report.Occurrences) != 1 || report.Occurrences[0].Workspace != tc.want {
				t.Fatal("declared workspace resolution changed", report, tc.want)
			}
			task := report.Occurrences[0]
			if tc.admitted {
				assertPlanRuntimeUnverified(t, report)
			} else if report.Admitted || report.Identity != "" || task.Status != "unadmitted" || task.Reason != "unsupported_workspace_controls" || task.DefinitionDigest != "" || task.OutputDigest != "" {
				t.Fatal("outside declared scope acquired successful control evidence", report)
			}
		})
	}
}

func TestWorkerWorkspaceScopeRetainsRealpathSemantics(t *testing.T) {
	root := t.TempDir()
	scope, child, sibling := filepath.Join(root, "safe"), filepath.Join(root, "safe", "child"), filepath.Join(root, "other")
	for _, dir := range []string{scope, child, sibling} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	outsideLink := filepath.Join(root, "outside-link")
	insideLink := filepath.Join(scope, "outside-target")
	if err := os.Symlink(child, outsideLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sibling, insideLink); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"reader": {Workspace: scope}}}}
	for _, tc := range []struct {
		name, target string
		admitted     bool
	}{
		{"equal", scope, true},
		{"child", child, true},
		{"sibling", sibling, false},
		{"lexical-outside-real-inside", outsideLink, true},
		{"lexical-inside-real-outside", insideLink, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runner.WithWorkerWorkspace("reader", tc.target)
			if (err == nil) != tc.admitted {
				t.Fatal("production realpath scope behavior changed", tc.target, err)
			}
			if tc.name == "lexical-outside-real-inside" && workerWorkspaceWithinScope(scope, tc.target) || tc.name == "lexical-inside-real-outside" && !workerWorkspaceWithinScope(scope, tc.target) {
				t.Fatal("fixture does not distinguish declared paths from realpaths")
			}
		})
	}
}

func TestInspectPlanPolicyDenialsDoNotProbeRuntime(t *testing.T) {
	for _, variant := range []string{"turns", "workspace"} {
		t.Run(variant, func(t *testing.T) {
			root := t.TempDir()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer server.Close()
			t.Setenv("PATH", root)
			t.Setenv("TOKEN_REFERENCE", "API_POLICY_SECRET_CANARY")
			request := nativePlanFixture()
			request.Workspace = root
			replacePlanSource(&request, request.Config, func(s string) string {
				s = strings.ReplaceAll(s, "    model:", "    command: "+filepath.Join(root, "must-not-run")+"\n    model:")
				return strings.ReplaceAll(s, "mode: native,", "mode: gateway, endpoint: '"+server.URL+"',")
			})
			reason := "unsupported_turn_controls"
			replacePlanSource(&request, request.Workflow, func(s string) string {
				if variant == "workspace" {
					reason = "unsupported_workspace_controls"
					return strings.Replace(s, "prompt: Review", "prompt: Review, workspace: /outside-declared-scope", 1)
				}
				return strings.Replace(s, "prompt: Review", "prompt: Review, turns: 33", 1)
			})
			report := inspectTestPlan(t, request)
			encoded, _ := json.Marshal(report)
			if report.Admitted || report.Identity != "" || len(report.Occurrences) != 1 || report.Occurrences[0].Reason != reason || calls.Load() != 0 || strings.Contains(string(encoded), "API_POLICY_SECRET_CANARY") {
				t.Fatal("policy denial performed a runtime effect or lost its fixed reason", report, calls.Load())
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatal("policy denial created runtime state", entries, err)
			}
		})
	}
}
