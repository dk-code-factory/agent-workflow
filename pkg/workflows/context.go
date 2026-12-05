package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

func decodeJSONWithNumbers(data []byte, value any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

type Delivery struct {
	Channel, ChatID, TopicID, ThreadTS, MessageID, ReplyToMessageID string
	ReplyHandles                                                    map[string]string
}

type StepLifecycle struct {
	Verifications []any                      `json:"verifications,omitempty"`
	Candidate     map[string]any             `json:"candidate,omitempty"`
	Verification  any                        `json:"verification,omitempty"`
	Agent         string                     `json:"agent,omitempty"`
	OriginalError string                     `json:"original_error,omitempty"`
	OriginalClass string                     `json:"original_class,omitempty"`
	Deadline      time.Time                  `json:"deadline"`
	Handlers      map[string][]StepExecution `json:"handlers,omitempty"`
	Skipped       map[string]string          `json:"skipped,omitempty"`
}

type StepExecution struct {
	Reuse                    *StepReuse     `json:"reuse,omitempty"`
	Lifecycle                *StepLifecycle `json:"lifecycle,omitempty"`
	FailureClass             string         `json:"failure_class,omitempty"`
	FailureIdentities        []string       `json:"failure_identities,omitempty"`
	WorkerUnsafeFailureClass string         `json:"worker_unsafe_failure_class,omitempty"`
	UnsafeFailureClass       string         `json:"unsafe_failure_class,omitempty"`
	AttemptID                string         `json:"attempt_id,omitempty"`
	StartedAt                time.Time      `json:"started_at,omitempty"`
	FinishedAt               time.Time      `json:"finished_at,omitempty"`
	ID                       string         `json:"id"`
	Status                   string         `json:"status"`
	Outputs                  map[string]any `json:"outputs,omitempty"`
	Error                    string         `json:"error,omitempty"`
}

type JobIteration struct {
	Number  int                      `json:"number"`
	Status  string                   `json:"status"`
	Outputs map[string]any           `json:"outputs,omitempty"`
	Steps   map[string]StepExecution `json:"steps,omitempty"`
	Error   string                   `json:"error,omitempty"`
}

type JobExecution struct {
	ChildRunID               string                   `json:"child_run_id,omitempty"`
	ChildJobs                map[string]JobExecution  `json:"child_jobs,omitempty"`
	Items                    []IterationItemResult    `json:"items,omitempty"`
	Complete                 bool                     `json:"complete,omitempty"`
	FailureClass             string                   `json:"failure_class,omitempty"`
	FailureIdentities        []string                 `json:"failure_identities,omitempty"`
	WorkerUnsafeFailureClass string                   `json:"worker_unsafe_failure_class,omitempty"`
	UnsafeFailureClass       string                   `json:"unsafe_failure_class,omitempty"`
	Iterations               []JobIteration           `json:"iterations,omitempty"`
	ID                       string                   `json:"id"`
	Status                   string                   `json:"status"`
	Outputs                  map[string]any           `json:"outputs,omitempty"`
	Steps                    map[string]StepExecution `json:"steps,omitempty"`
	Error                    string                   `json:"error,omitempty"`
}

type AgentRequest struct {
	Skill         *SkillInvocation
	SkillRoot     string
	SkillEvidence *SkillEvidence
	// AuthorizeSkillChild commits the original native child allowance before dispatch.
	AuthorizeSkillChild func(context.Context, SkillChildObservation) error
	Definition          *AgentDefinition
	Input               any
	Turns               int

	// SessionOwnerID retains controller-owned provider state across conversation turns.
	SessionOwnerID string
	ObserveUsage   func(UsageUpdate) error
	Tools          *InvocationTools
	Generation     int64
	ParentWorkerID string
	RunID          string
	InvocationID   string
	RepairOnly     bool
	AgentID        string
	Model          string
	Prompt         string
	Workspace      string
	Output         *AgentOutputContract
}

type AgentRunner interface {
	RunAgent(context.Context, AgentRequest) (map[string]any, error)
}

func cloneJSONValue(v any) any {
	value, _ := cloneJSONValueChecked(v, nil)
	return value
}

// The optional check belongs to a bounded caller; ordinary clones retain the
// same values and ownership without imposing a new execution admission policy.
func cloneJSONValueChecked(v any, check func() error) (any, error) {
	if check != nil {
		if err := check(); err != nil {
			return nil, err
		}
	}
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, err := range constructionKeys(x, check) {
			if err != nil {
				return nil, err
			}
			value, err := cloneJSONValueChecked(x[k], check)
			if err != nil {
				return nil, err
			}
			out[k] = value
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			value, err := cloneJSONValueChecked(v, check)
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	default:
		return v, nil
	}
}

func nativeString(m map[string]any, key string) string { v, _ := m[key].(string); return v }
func nativeInt(m map[string]any, key string, fallback int) int {
	switch v := m[key].(type) {
	case int:
		return v
	case float64:
		return int(v)
	case json.Number:
		n, err := v.Int64()
		if err == nil {
			return int(n)
		}
		return fallback
	default:
		return fallback
	}
}

// SessionRunner is the live-provider contract. Compatibility adapters report
// their limitations explicitly; callers must not infer resumability from IDs.
type ProviderCapabilities struct {
	Sessions         bool `json:"sessions"`
	Resume           bool `json:"resume"`
	Interrupt        bool `json:"interrupt"`
	StructuredOutput bool `json:"structured_output"`
	ManagedPolicy    bool `json:"managed_policy"`
}
type ProviderEvent struct {
	Type      string         `json:"type"`
	SessionID string         `json:"session_id,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}
type SessionRequest struct {
	AgentRequest
	SessionID string
}
type SessionResult struct {
	TaskEffort      *NativeTaskEffortEvidence `json:"task_effort,omitempty"`
	TaskPolicy      *NativeTaskPolicyEvidence `json:"task_policy,omitempty"`
	ProviderStatus  string                    `json:"provider_status,omitempty"`
	ProviderVersion string                    `json:"provider_version,omitempty"`
	SessionID       string                    `json:"session_id"`
	Status          string                    `json:"status"`
	Outputs         map[string]any            `json:"outputs,omitempty"`
}
type SessionRunner interface {
	Capabilities(string) (ProviderCapabilities, error)
	RunTurn(context.Context, SessionRequest, func(ProviderEvent)) (SessionResult, error)
}

func cloneJSONMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	return cloneJSONValue(value).(map[string]any)
}
