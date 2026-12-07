package clirunner

// Original pure admission writers, retained as historical test oracles.
import (
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
)

func legacyOracleAdmitSkillTaskControls(role Agent, plan *workflows.SkillInvocation) (*workflows.SkillInvocation, error) {
	if err := validateSkillTaskControls(role, plan); err != nil {
		return nil, err
	}
	copy := *plan
	switch role.Provider {
	case "claude-sdk":
		if len(role.MCPGrants) != 0 {
			return nil, fmt.Errorf("selected skill broker authority is not certified")
		}
		for _, tool := range role.Tools {
			if tool != "Read" {
				return nil, fmt.Errorf("selected Claude skill native tools exceed certified Read authority")
			}
		}
		if len(plan.Children) != 0 {
			return legacyOraclePinSkillChildProfile(plan, role)
		}
		if plan.ResolvedEffort != "" || len(plan.EffectiveTools) != 0 {
			return nil, fmt.Errorf("unsupported retained skill resolved controls")
		}
		if copy.Profile != "" && copy.Profile != "claude-sdk@0.3.332/local-skill-v1" || copy.ContinuationRequiresEvidence {
			return nil, fmt.Errorf("unsupported retained skill capability profile")
		}
		copy.Profile = "claude-sdk@0.3.332/local-skill-v1"
	case "codex-app-server":
		if len(plan.Children) != 0 || plan.ResolvedEffort != "" || len(plan.EffectiveTools) != 0 || role.Sandbox != "" && role.Sandbox != "read-only" {
			return nil, fmt.Errorf("unsupported Codex selected skill child/permission profile")
		}
		if plan.Arguments != "" {
			return nil, fmt.Errorf("Codex typed skill arguments are not certified")
		}
		if copy.Profile != "" && (copy.Profile != codexSkillProfile || !copy.ContinuationRequiresEvidence) {
			return nil, fmt.Errorf("unsupported retained skill capability profile")
		}
		copy.Profile = codexSkillProfile
		copy.ContinuationRequiresEvidence = true
	default:
		return nil, fmt.Errorf("unsupported supplied-skill provider")
	}
	return &copy, nil
}

func legacyOraclePinSkillChildProfile(plan *workflows.SkillInvocation, role Agent) (*workflows.SkillInvocation, error) {
	if plan.Model != "claude-sonnet-4-6" || plan.Effort != "" || plan.ResolvedEffort != "" && plan.ResolvedEffort != "high" || len(plan.Children) != 1 || len(role.MCPGrants) != 0 || !slices.Contains(role.Tools, "Read") {
		return nil, fmt.Errorf("unsupported native skill child authority/model/effort")
	}
	for _, tool := range role.Tools {
		if tool != "Read" {
			return nil, fmt.Errorf("native skill child requires certified parent Read ceiling")
		}
	}
	copy := *plan
	copy.Children = append([]workflows.SkillChild(nil), plan.Children...)
	child := &copy.Children[0]
	if !regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`).MatchString(child.Name) || len(child.Name) > 48 || child.Type != "aw-child-"+child.Name || child.Prompt == "" || child.Description == "" || len(child.Description) > 512 || len(child.Resources) == 0 || child.Model != plan.Model || child.Effort != "" && child.Effort != "high" || child.MaxTurns != 2 || child.MaxCalls != 1 || child.Background || !slices.Equal(child.Tools, []string{"Read"}) {
		return nil, fmt.Errorf("unsupported retained native child controls")
	}
	for _, name := range child.Resources {
		if filepath.IsAbs(name) || name == "." || name == ".." || strings.HasPrefix(name, "../") || filepath.ToSlash(filepath.Clean(name)) != name {
			return nil, fmt.Errorf("invalid retained child resource path")
		}
	}
	copy.Profile = "claude-sdk@0.3.332/sonnet46-one-read-child-v1"
	copy.ContinuationRequiresEvidence = true
	copy.ResolvedEffort = "high"
	copy.EffectiveTools = append([]string(nil), role.Tools...)
	slices.Sort(copy.EffectiveTools)
	copy.EffectiveTools = slices.Compact(copy.EffectiveTools)
	if len(plan.EffectiveTools) != 0 && !slices.Equal(plan.EffectiveTools, copy.EffectiveTools) {
		return nil, fmt.Errorf("retained native child effective authority changed")
	}
	child.Effort = "high"
	if plan.Profile != "" && !reflect.DeepEqual(plan, &copy) {
		return nil, fmt.Errorf("retained native child capability controls changed")
	}
	return &copy, nil
}

func legacyOracleValidateNativeTaskDefinition(role Agent, definition *workflows.AgentDefinition) error {
	_, err := legacyOracleNativeEffortProfile(role, definition)
	return err
}

func legacyOracleAdmitNativeTaskControls(role Agent, definition *workflows.AgentDefinition) (*workflows.AgentDefinition, error) {
	if err := legacyOracleValidateNativeTaskDefinition(role, definition); err != nil {
		return nil, err
	}
	result := *definition
	var err error
	result.NativeEffortProfile, err = legacyOracleNativeEffortProfile(role, definition)
	if err != nil {
		return nil, err
	}
	result.NativePolicy, err = legacyOracleAdmitNativePolicyControls(role, definition)
	if err != nil {
		return nil, err
	}
	if result.Model == "" {
		result.Model = role.Model
	}
	return &result, nil
}

func legacyOracleNativeEffortProfile(role Agent, d *workflows.AgentDefinition) (string, error) {
	if d.NativeEffortProfile != "" && d.NativeEffortProfile != "claude-sdk@0.3.332/cli-2.1.332/sonnet46-native-high-v1" {
		return "", fmt.Errorf("native effort profile changed")
	}
	if role.Provider != "claude-sdk" || d.ReasoningEffort == "" {
		if d.NativeEffortProfile != "" {
			return "", fmt.Errorf("native effort profile lacks its declaration/runtime")
		}
		return "", nil
	}
	model := d.Model
	if model == "" {
		model = role.Model
	}
	if d.ReasoningEffort != "high" || model != workflows.ClaudeNativeHighModel || role.Execution.Mode != "" && role.Execution.Mode != "local" || d.ToolPolicy != "" || d.NativePolicy != nil || "0.3.332" != "0.3.332" {
		return "", fmt.Errorf("Claude reasoning-effort requires the pinned local Sonnet 4.6 high profile")
	}
	return "claude-sdk@0.3.332/cli-2.1.332/sonnet46-native-high-v1", nil
}

func legacyOracleValidateNativePolicyDeclaration(role Agent, definition *workflows.AgentDefinition) error {
	if definition.ToolPolicy == "" {
		if definition.NativePolicy != nil {
			return fmt.Errorf("native task policy lacks its declaration")
		}
		return nil
	}
	if definition.ToolPolicy != "read-only" || role.Provider != "claude-sdk" || role.Execution.Mode == "container" || "0.3.332" != "0.3.332" {
		return fmt.Errorf("native task read-only policy requires the pinned local Claude SDK runtime")
	}
	return nil
}

func legacyOracleAdmitNativePolicyControls(role Agent, definition *workflows.AgentDefinition) (*workflows.NativeTaskPolicy, error) {
	if err := legacyOracleValidateNativePolicyDeclaration(role, definition); err != nil {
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
	policy := &workflows.NativeTaskPolicy{Mode: "read-only", Provider: "claude-sdk", Profile: "claude-sdk@0.3.332/native-task-read-only-v1", NativeTools: tools}
	if definition.NativePolicy != nil && !reflect.DeepEqual(definition.NativePolicy, policy) {
		return nil, fmt.Errorf("retained native task read-only policy changed")
	}
	return policy, nil
}
