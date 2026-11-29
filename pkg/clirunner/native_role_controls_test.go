package clirunner

import (
	"reflect"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestNativeTaskRoleReasonsPreserveProductionDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, reason, diagnostic string
		agent                    Agent
	}{
		{name: "missing", reason: "unconfigured_native_role", diagnostic: `agent/run references unconfigured runtime role "selected"`},
		{name: "provider", agent: Agent{Provider: "codex"}, reason: "unsupported_native_provider", diagnostic: "agent/run requires runtime provider codex-app-server or claude-sdk"},
		{name: "tools", agent: Agent{Provider: "codex-app-server", Tools: []string{"Read"}}, reason: "uncertified_codex_tool_subset", diagnostic: "Codex managed tool subsets are not certified"},
		{name: "empty-tools", agent: Agent{Provider: "codex-app-server", Tools: []string{}}, reason: "uncertified_codex_tool_subset", diagnostic: "Codex managed tool subsets are not certified"},
		{name: "managed-build", agent: Agent{Provider: "codex-app-server", ManagedBuild: &ManagedBuild{}, Execution: Execution{NetworkRuntime: "fixture-only"}}, reason: "invalid_managed_build_role", diagnostic: "managed Codex build requires Linux amd64 local or pinned container execution; network-runtime transports remain unverified"},
		{name: "supported", agent: Agent{Provider: "claude-sdk", Model: "original-model"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Agents: map[string]Agent{}}
			if tc.name != "missing" {
				cfg.Agents["selected"] = tc.agent
			}
			checked, reason, err := checkNativeTaskRole(cfg, "selected")
			production, productionErr := nativeTaskRole(cfg, "selected")
			if reason != tc.reason || !reflect.DeepEqual(checked, production) {
				t.Fatal("structural check and production role resolution disagree", reason, checked, production)
			}
			if tc.diagnostic == "" {
				if err != nil || productionErr != nil || !reflect.DeepEqual(production, tc.agent) {
					t.Fatal("supported role changed", checked, err, productionErr)
				}
			} else if err == nil || productionErr == nil || err.Error() != tc.diagnostic || productionErr.Error() != tc.diagnostic {
				t.Fatal("production rejection diagnostic changed", err, productionErr)
			}
		})
	}
}

func TestSharedConfigControlsRetainStrictCleanupAndInstructions(t *testing.T) {
	cfg := Config{Execution: Execution{Mode: "local", Cleanup: "strict"}}
	original := Agent{Model: "original-model", Tools: []string{"Read"}, Instructions: []string{"role.md"}}
	role, err := inheritRoleExecution(cfg, "reader", original)
	if err != nil || !reflect.DeepEqual(role.Execution, cfg.Execution) {
		t.Fatal("role did not inherit original strict execution controls", role, err)
	}
	budget := workflows.MaxHelperBytes
	role, err = loadRoleInstructions(t.Context(), role, func(resource string) ([]byte, error) {
		if resource != "role.md" {
			t.Fatalf("instruction source changed: %q", resource)
		}
		return []byte("Captured role instructions.\n"), nil
	}, &budget)
	if err != nil || role.InstructionText != "Captured role instructions.\n\n" || role.Model != original.Model || !reflect.DeepEqual(role.Tools, original.Tools) || !reflect.DeepEqual(role.Instructions, original.Instructions) {
		t.Fatal("shared instruction capture changed role controls or source bytes", role, err)
	}
	original.Execution.Cleanup = "best-effort"
	if _, err := inheritRoleExecution(cfg, "reader", original); err == nil || err.Error() != "agent reader cannot weaken global strict cleanup" {
		t.Fatal("role weakened inherited strict cleanup", err)
	}
}
