package clirunner

// Original037a pure writer; Codex profile is frozen literally, never relabeled.
import (
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func original172AdmitSkillTaskControls(role Agent, plan *workflows.SkillInvocation) (*workflows.SkillInvocation, error) {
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
			return pinSkillChildProfile(plan, role)
		}
		if plan.ResolvedEffort != "" || len(plan.EffectiveTools) != 0 {
			return nil, fmt.Errorf("unsupported retained skill resolved controls")
		}
		if copy.Profile != "" && copy.Profile != claudeSkillProfile || copy.ContinuationRequiresEvidence {
			return nil, fmt.Errorf("unsupported retained skill capability profile")
		}
		copy.Profile = claudeSkillProfile
	case "codex-app-server":
		if len(plan.Children) != 0 || plan.ResolvedEffort != "" || len(plan.EffectiveTools) != 0 || role.Sandbox != "" && role.Sandbox != "read-only" {
			return nil, fmt.Errorf("unsupported Codex selected skill child/permission profile")
		}
		if plan.Arguments != "" {
			return nil, fmt.Errorf("Codex typed skill arguments are not certified")
		}
		if copy.Profile != "" && (copy.Profile != "codex-app-server@0.172.0/local-skill-no-delegation-v1" || !copy.ContinuationRequiresEvidence) {
			return nil, fmt.Errorf("unsupported retained skill capability profile")
		}
		copy.Profile = "codex-app-server@0.172.0/local-skill-no-delegation-v1"
		copy.ContinuationRequiresEvidence = true
	default:
		return nil, fmt.Errorf("unsupported supplied-skill provider")
	}
	return &copy, nil
}
