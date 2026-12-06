package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

const IterIdentityCapturePurpose = "iter-identity"
const IterIdentityCaptureCorrelation = "cf-iter-identity-v1"

// IdentityCaptureProvenance derives the only identity subsidiary from the
// original request. It cannot choose another root, correlation or native role.
func IdentityCaptureProvenance(p DispatchProvenance) DispatchProvenance {
	p.NativeRole = ""
	p.Purpose = IterIdentityCapturePurpose
	p.CorrelationKey = IterIdentityCaptureCorrelation
	p.AdmissionID = DispatchSessionRequestID(p.RequestID, p.CorrelationKey)
	p.ResultWorkflow = ""
	p.ResultJob = ""
	p.ResultStep = ""
	return p
}

// CheckIdentityCapture requires the original finite helper-only root and its
// direct declared result projection. Inspection never starts the helper.
func (c *NativePlanCapture) CheckIdentityCapture(ctx context.Context, entry string) error {
	plan, err := c.Inspect(ctx, entry)
	if err != nil {
		return err
	}
	if len(plan.Tasks) != 0 || len(plan.calls) != 1 {
		return fmt.Errorf("identity capture must be helper-only")
	}
	raw, ok := c.ReadFile(entry)
	if !ok {
		return nativePlanInvalid()
	}
	w, err := Parse(raw)
	if err != nil {
		return err
	}
	if w.On.WorkflowCall == nil || len(w.On.WorkflowCall.Inputs) != 1 || len(w.On.WorkflowCall.Outputs) != 1 || len(w.Jobs) != 1 {
		return fmt.Errorf("identity capture requires its closed root contract")
	}
	if input, ok := w.On.WorkflowCall.Inputs["request"]; !ok || input.Type != "string" || !input.Required || input.Default != nil {
		return fmt.Errorf("identity capture request input missing")
	}
	if _, ok := w.On.WorkflowCall.Outputs["identity"]; !ok {
		return fmt.Errorf("identity capture output missing")
	}
	for jobID, job := range w.Jobs {
		if job.Container == nil || len(job.Steps) != 1 || len(job.Outputs) != 1 {
			return fmt.Errorf("identity capture requires one container helper")
		}
		step := job.Steps[0]
		if len(step.Input) != 1 || step.Input["request"] != "${{ inputs.request }}" || step.Protocol != "action-v1" || step.CallerDeadline != "original-context-v1" || describeStep(step).Kind != stepContainerAction || job.Outputs["identity"] != "${{ steps."+step.ID+".outputs }}" || w.On.WorkflowCall.Outputs["identity"].Value != "${{ jobs."+jobID+".outputs.identity }}" {
			return fmt.Errorf("identity capture result must project the original helper")
		}
	}
	return nil
}

// DispatchIdentityCaptureResult is a finalized helper result, never a native
// session, routing decision, permission or execution grant.
type DispatchIdentityCaptureResult struct {
	CallerDeadline     *CallerDeadline     `json:"caller_deadline"`
	Version            int                 `json:"version"`
	ExecutionAuthority string              `json:"execution_authority"`
	Capture            *DispatchProjection `json:"capture"`
	PlanIdentity       string              `json:"plan_identity"`
	Terminal           bool                `json:"terminal"`
	Succeeded          bool                `json:"succeeded"`
	Ready              bool                `json:"ready"`
	Outputs            map[string]any      `json:"outputs,omitempty"`
}

func (r *DispatchIdentityCaptureResult) Validate() error {
	if r == nil || r.CallerDeadline == nil || r.CallerDeadline.Version != 1 || r.CallerDeadline.Clock != "linux-clock-monotonic-v1" || r.CallerDeadline.EndNS <= 0 || len(r.CallerDeadline.BootID) != 36 || r.Version != 1 || r.ExecutionAuthority != "none" || r.Capture == nil || r.Capture.Validate() != nil || r.Capture.Provenance.Purpose != IterIdentityCapturePurpose || r.Capture.Provenance.CorrelationKey != IterIdentityCaptureCorrelation || len(r.PlanIdentity) != 64 || !hexID(r.PlanIdentity) || r.Terminal != dispatchWorkflowTerminal(r.Capture.Status) || r.Succeeded != (r.Capture.Status == RunStatusSucceeded) || r.Ready && (!r.Succeeded || len(r.Outputs) != 1 || r.Outputs["identity"] == nil) || !r.Ready && r.Outputs != nil {
		return fmt.Errorf("invalid identity capture result")
	}
	raw, err := json.Marshal(struct {
		Kind   string                         `json:"kind"`
		Result *DispatchIdentityCaptureResult `json:"result"`
	}{"result", r})
	size := len(raw)
	for _, value := range string(raw) {
		if value >= 0x7f {
			escaped := 6
			if value > 0xffff {
				escaped = 12
			}
			size += escaped - utf8.RuneLen(value)
		}
	}
	if err != nil || size > 1<<20 {
		return fmt.Errorf("invalid or oversized identity capture result")
	}
	return nil
}

func (s *SQLiteStore) DispatchIdentityCaptureResult(ctx context.Context, runID, expected string, p DispatchProvenance) (*DispatchIdentityCaptureResult, error) {
	if p.Purpose != IterIdentityCapturePurpose || p != IdentityCaptureProvenance(p) {
		return nil, fmt.Errorf("identity capture binding required")
	}
	// This fence is local to one result observation. All source, policy and
	// family verification below still runs; a changed row cannot mix an earlier
	// projection or receipt with a later owner/budget.
	before, err := s.identityCaptureReadFence(ctx, runID)
	if err != nil {
		return nil, err
	}
	run, projection, err := s.checkedDispatchSession(ctx, runID, expected, p)
	if err != nil {
		return nil, err
	}
	bound, err := s.ReadNativePlanExecution(ctx, runID, expected)
	if err != nil {
		return nil, err
	}
	if err = bound.Capture.CheckIdentityCapture(ctx, bound.Entry); err != nil {
		return nil, err
	}
	_, snapshot, err := s.Load(ctx, runID)
	if err != nil {
		return nil, err
	}
	if snapshot.CallerDeadline == nil {
		return nil, fmt.Errorf("identity capture original deadline missing")
	}
	deadline := *snapshot.CallerDeadline
	out := &DispatchIdentityCaptureResult{CallerDeadline: &deadline, Version: 1, ExecutionAuthority: "none", Capture: projection, PlanIdentity: expected, Terminal: dispatchWorkflowTerminal(run.Status), Succeeded: run.Status == RunStatusSucceeded}
	if out.Succeeded && !run.FinishedAt.IsZero() {
		// The closed source projects this sole original action directly. Join all
		// persisted projections to its completed journal, rather than treating a
		// root-output object as a successful immutable helper receipt by itself.
		raw, _ := bound.Capture.ReadFile(bound.Entry)
		workflow, parseErr := Parse(raw)
		if parseErr != nil {
			return nil, parseErr
		}
		records, journalErr := s.ActionAttempts(ctx, run.ID)
		if journalErr != nil {
			return nil, journalErr
		}
		for jobID, job := range workflow.Jobs {
			step := job.Steps[0]
			physical := run.Jobs[jobID].Steps[step.ID]
			var original *ActionAttempt
			for index := range records {
				record := &records[index]
				if record.Attempt.ID == physical.AttemptID {
					if original != nil {
						return nil, fmt.Errorf("ambiguous identity capture action")
					}
					original = record
				}
			}
			if original == nil || original.State != "completed" || original.Attempt.Status != RunStatusSucceeded || original.Context.RunID != run.ID || original.Context.JobID != jobID || original.Context.StepID != step.ID || original.Context.Iteration != 1 || original.Contract.Name != containerActionName(bound.Entry, jobID, step.ID) {
				return nil, fmt.Errorf("identity capture original action is not completed")
			}
			var input map[string]any
			var identity map[string]any
			if decodeJSONWithNumbers(original.Input, &input) != nil || !JSONValuesEqual(input, map[string]any{"request": snapshot.Inputs["request"]}) || decodeJSONWithNumbers(original.Result.Output, &identity) != nil || !JSONValuesEqual(run.Outputs["identity"], identity) || !JSONValuesEqual(run.Jobs[jobID].Outputs["identity"], identity) || !JSONValuesEqual(physical.Outputs, identity) {
				return nil, fmt.Errorf("identity capture result differs from original action")
			}
		}

		value, present := run.Outputs["identity"]
		if !present || value == nil {
			return nil, fmt.Errorf("identity capture declared result missing")
		}
		out.Ready = true
		out.Outputs = map[string]any{"identity": value}
	}
	if err = out.Validate(); err != nil {
		return nil, err
	}
	after, err := s.identityCaptureReadFence(ctx, runID)
	if err != nil {
		return nil, err
	}
	if before != after {
		return nil, fmt.Errorf("identity capture changed during result observation")
	}
	return out, ctx.Err()
}

// DispatcherIdentityCaptureDeadline verifies the original fixed subsidiary and
// returns its retained caller budget. Expiry is checked only when executing;
// completed evidence remains readable after the original caller has ended.
func (s *SQLiteStore) DispatcherIdentityCaptureDeadline(ctx context.Context, root DispatchProvenance, expected string) (*CallerDeadline, error) {
	if root.Purpose != "workflow" || root.CorrelationKey != "" || len(expected) != 64 || !hexID(expected) {
		return nil, fmt.Errorf("invalid workflow capture join")
	}
	p := IdentityCaptureProvenance(root)
	projection, err := s.DispatchRequest(ctx, p.AdmissionRequestID())
	if err != nil {
		return nil, err
	}
	if projection.Provenance != p {
		return nil, fmt.Errorf("identity capture original scope differs")
	}
	result, err := s.DispatchIdentityCaptureResult(ctx, projection.RunID, expected, p)
	if err != nil {
		return nil, err
	}
	if !result.Ready {
		return nil, fmt.Errorf("identity capture is not finalized")
	}
	_, snap, err := s.Load(ctx, projection.RunID)
	if err != nil {
		return nil, err
	}
	if snap.CallerDeadline == nil {
		return nil, fmt.Errorf("identity capture original deadline missing")
	}
	copy := *snap.CallerDeadline
	return &copy, nil
}

// Hash only the already bounded checkpoint bytes; never retain a graph or a
// reusable verification result beyond this call. Every SELECT releases its row.
type identityCaptureFence struct {
	record, snapshot [32]byte
	generation       int64
	owner            string
}

func (s *SQLiteStore) identityCaptureReadFence(ctx context.Context, run string) (identityCaptureFence, error) {
	var out identityCaptureFence
	var record, snapshot []byte
	if err := s.db.QueryRowContext(ctx, "SELECT record,snapshot,generation,owner FROM runs WHERE id=?", run).Scan(&record, &snapshot, &out.generation, &out.owner); err != nil {
		return out, err
	}
	out.record, out.snapshot = sha256.Sum256(record), sha256.Sum256(snapshot)
	return out, ctx.Err()
}
