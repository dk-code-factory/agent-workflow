package workflows

import "fmt"

// ClaudeNativeHighProfile is an expected compatibility contract, not an
// assertion that a provider has applied the requested effort.
const ClaudeNativeHighProfile = "claude-sdk@0.3.334/cli-2.1.334/sonnet46-native-high-v1"
const legacyClaudeNativeHighProfile = "claude-sdk@0.3.332/cli-2.1.332/sonnet46-native-high-v1"
const ClaudeNativeHighModel = "claude-sonnet-4-6"

// NativeTaskEffortEvidence contains only controller-bound applied controls.
// TaskAttemptID is added by the durable worker after the SDK terminal checkpoint.
type NativeTaskEffortEvidence struct {
	Profile            string `json:"profile"`
	Model              string `json:"model"`
	Requested          string `json:"requested"`
	Applied            string `json:"applied"`
	DefinitionIdentity string `json:"definition_identity"`
	Agent              string `json:"agent"`
	InvocationID       string `json:"invocation_id"`
	TaskAttemptID      string `json:"task_attempt_id"`
	SessionFingerprint string `json:"session_fingerprint"`
}

// NativeTaskDefinitionIdentity binds the resolved definition and retained source,
// including the internal compatibility profile, rather than just its YAML bytes.
func NativeTaskDefinitionIdentity(d *AgentDefinition) string { return actionHash(d) }

func validateNativeTaskEffort(d *AgentDefinition) error {
	if d == nil || d.NativeEffortProfile == "" {
		return nil
	}
	if (d.NativeEffortProfile != ClaudeNativeHighProfile && d.NativeEffortProfile != legacyClaudeNativeHighProfile) || d.Model != ClaudeNativeHighModel || d.ReasoningEffort != "high" || d.ToolPolicy != "" || d.NativePolicy != nil {
		return fmt.Errorf("%w: native effort profile changed", ErrActionIntegrity)
	}
	return nil
}

func validateWorkerNativeEffort(w Worker, runner SessionRunner) error {
	if err := validateNativeTaskEffort(w.Definition); err != nil {
		return err
	}
	// Re-admit unmarked high as well: a historical Claude task must not silently
	// acquire a new profile after recovery. Codex high remains unchanged.
	if w.Definition == nil || w.Definition.NativeEffortProfile == "" && w.Definition.ReasoningEffort != "high" {
		return nil
	}
	validator, ok := runner.(NativeTaskRunner)
	if !ok {
		if w.Definition.NativeEffortProfile == "" {
			return nil
		}
		return fmt.Errorf("native effort requires an enforcing runtime")
	}
	admitted, err := validator.AdmitNativeTask(w.Definition)
	if err != nil {
		return err
	}
	if actionHash(admitted) != actionHash(w.Definition) || w.Definition.NativeEffortProfile != "" && w.Skill != nil {
		return fmt.Errorf("%w: retained native effort changed", ErrActionIntegrity)
	}
	return nil
}

func retainNativeTaskEffort(w Worker, m WorkerMessage, r *SessionResult, success bool) error {
	if w.Definition == nil || w.Definition.NativeEffortProfile == "" {
		r.TaskEffort = nil
		return nil
	}
	if err := validateNativeTaskEffort(w.Definition); err != nil {
		r.TaskEffort = nil
		return err
	}
	e := r.TaskEffort
	if e == nil && !success {
		return nil
	}
	if e == nil || w.ID == "" || m.ID == "" || m.TaskAttemptID == "" || m.WorkerID != w.ID || m.RepairOnly || m.Model != "" && m.Model != w.Definition.Model || m.Output != nil && m.Output.RepairAttempts > 0 || w.Skill != nil || r.SessionID == "" || len(r.SessionID) > 256 || e.Profile != w.Definition.NativeEffortProfile || e.Model != w.Definition.Model || e.Requested != "high" || e.Applied != "high" || e.DefinitionIdentity != NativeTaskDefinitionIdentity(w.Definition) || e.Agent != w.ID || e.InvocationID != m.ID || e.SessionFingerprint != NativeTaskSessionFingerprint(r.SessionID) || e.TaskAttemptID != "" && e.TaskAttemptID != m.TaskAttemptID || len(e.Agent) > 256 || len(e.InvocationID) > 256 || len(m.TaskAttemptID) > 256 {
		r.TaskEffort = nil
		return fmt.Errorf("%w: native effort evidence is missing or changed", ErrActionIntegrity)
	}
	copy := *e
	copy.TaskAttemptID = m.TaskAttemptID
	r.TaskEffort = &copy
	return nil
}

func validateRetainedNativeTaskEffort(w Worker, m WorkerMessage) error {
	if w.Definition == nil || w.Definition.NativeEffortProfile == "" {
		if m.Result.TaskEffort != nil {
			return fmt.Errorf("%w: unrequested retained native effort", ErrActionIntegrity)
		}
		return nil
	}
	retained := m.Result
	if err := retainNativeTaskEffort(w, m, &retained, m.Status == RunStatusSucceeded); err != nil {
		return err
	}
	if actionHash(retained) != actionHash(m.Result) {
		return fmt.Errorf("%w: retained native effort binding changed", ErrActionIntegrity)
	}
	return nil
}
