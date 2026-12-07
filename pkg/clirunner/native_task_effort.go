package clirunner

import (
	"fmt"
	"reflect"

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
	if d.ReasoningEffort != "high" || model != workflows.ClaudeNativeHighModel || role.Execution.Mode != "" && role.Execution.Mode != "local" || d.ToolPolicy != "" || d.NativePolicy != nil || ClaudeSDKVersion != "0.3.334" {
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

// ValidateRetainedNativeTask returns no runtime grant. Restore the original
// profile bytes after comparing the exact current control semantics; actual
// worker execution still uses current-only AdmitNativeTask.
func (r *Runner) ValidateRetainedNativeTask(d *workflows.AgentDefinition) error {
	if d == nil {
		return fmt.Errorf("missing retained native definition")
	}
	role, err := r.nativeTaskRuntime()
	if err != nil {
		return err
	}
	comparison := *d
	legacyHigh := d.NativeEffortProfile == "claude-sdk@0.3.332/cli-2.1.332/sonnet46-native-high-v1"
	legacyPolicy := d.NativePolicy != nil && d.NativePolicy.Profile == "claude-sdk@0.3.332/native-task-read-only-v1"
	if legacyHigh || legacyPolicy {
		if role.Provider != "claude-sdk" {
			return fmt.Errorf("retained native provider changed")
		}
		if legacyHigh {
			comparison.NativeEffortProfile = workflows.ClaudeNativeHighProfile
		}
		if legacyPolicy {
			policy := *d.NativePolicy
			policy.Profile = claudeNativeReadOnlyProfile
			comparison.NativePolicy = &policy
		}
	}
	admitted, err := admitNativeTaskControls(role, &comparison)
	if err != nil {
		return err
	}
	if legacyHigh {
		admitted.NativeEffortProfile = d.NativeEffortProfile
	}
	if legacyPolicy {
		admitted.NativePolicy.Profile = d.NativePolicy.Profile
	}
	if !reflect.DeepEqual(admitted, d) {
		return fmt.Errorf("retained native controls changed")
	}
	return nil
}
