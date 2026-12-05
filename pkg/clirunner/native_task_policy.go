package clirunner

import (
	"fmt"
	"reflect"
	"sort"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

const claudeNativeReadOnlyProfile = "claude-sdk@0.3.332/native-task-read-only-v1"

// validateNativePolicyDeclaration checks the controls that execution rejects
// before inspecting local SDK prerequisites.
func validateNativePolicyDeclaration(role Agent, definition *workflows.AgentDefinition) error {
	if definition.ToolPolicy == "" {
		if definition.NativePolicy != nil {
			return fmt.Errorf("native task policy lacks its declaration")
		}
		return nil
	}
	if definition.ToolPolicy != "read-only" || role.Provider != "claude-sdk" || role.Execution.Mode == "container" || ClaudeSDKVersion != "0.3.332" {
		return fmt.Errorf("native task read-only policy requires the pinned local Claude SDK runtime")
	}
	return nil
}

func verifyNativePolicyPrerequisites(role Agent, definition *workflows.AgentDefinition) error {
	if err := validateNativePolicyDeclaration(role, definition); err != nil {
		return err
	}
	if definition.ToolPolicy != "" || definition.NativeEffortProfile != "" || role.Provider == "claude-sdk" && definition.ReasoningEffort == "high" {
		return verifySDKBridge(role)
	}
	return nil
}

// admitNativePolicyControls resolves the exact grant without reading runtime
// files. Execution retains its prerequisite check before retained-grant checks.
func admitNativePolicyControls(role Agent, definition *workflows.AgentDefinition) (*workflows.NativeTaskPolicy, error) {
	if err := validateNativePolicyDeclaration(role, definition); err != nil {
		return nil, err
	}
	if definition.ToolPolicy == "" {
		return nil, nil
	}
	tools := []string{}
	seen := map[string]bool{}
	for _, name := range role.Tools {
		if (name == "Read" || name == "Glob" || name == "Grep") && !seen[name] {
			tools = append(tools, name)
			seen[name] = true
		}
	}
	sort.Strings(tools)
	policy := &workflows.NativeTaskPolicy{Mode: "read-only", Provider: "claude-sdk", Profile: claudeNativeReadOnlyProfile, NativeTools: tools}
	if definition.NativePolicy != nil && !reflect.DeepEqual(definition.NativePolicy, policy) {
		return nil, fmt.Errorf("retained native task read-only policy changed")
	}
	return policy, nil
}
