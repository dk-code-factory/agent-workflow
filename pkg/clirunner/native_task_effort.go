package clirunner

import (
	"fmt"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func nativeEffortProfile(role Agent, d *workflows.AgentDefinition) (string, error) {
	if d.NativeEffortProfile != "" && d.NativeEffortProfile != workflows.ClaudeNativeHighProfile {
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
	if d.ReasoningEffort != "high" || model != workflows.ClaudeNativeHighModel || role.Execution.Mode != "" && role.Execution.Mode != "local" || d.ToolPolicy != "" || d.NativePolicy != nil || ClaudeSDKVersion != "0.3.332" {
		return "", fmt.Errorf("Claude reasoning-effort requires the pinned local Sonnet 4.6 high profile")
	}
	return workflows.ClaudeNativeHighProfile, nil
}

func nativeEffortReceipt(req workflows.SessionRequest, result *workflows.SessionResult) error {
	if req.Definition == nil || req.Definition.NativeEffortProfile == "" {
		return nil
	}
	e := result.TaskEffort
	if e == nil || result.SessionID == "" || len(result.SessionID) > 256 || e.Profile != req.Definition.NativeEffortProfile || e.Model != req.Definition.Model || e.Requested != "high" || e.Applied != "high" || req.ParentWorkerID == "" || req.InvocationID == "" || len(req.ParentWorkerID) > 256 || len(req.InvocationID) > 256 {
		return fmt.Errorf("%w: native effort terminal evidence is missing", workflows.ErrActionIntegrity)
	}
	e.DefinitionIdentity = workflows.NativeTaskDefinitionIdentity(req.Definition)
	e.Agent, e.InvocationID = req.ParentWorkerID, req.InvocationID
	e.SessionFingerprint = workflows.NativeTaskSessionFingerprint(result.SessionID)
	return nil
}
