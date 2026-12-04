package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// MergeRedactionValues unions values without giving source labels precedence.
// Its result is for credential screening/redaction, never secret resolution.
func MergeRedactionValues(sets ...map[string]string) map[string]string {
	out := map[string]string{}
	next := 0
	for _, set := range sets {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			value := set[name]
			if value == "" || out[name] == value {
				continue
			}
			if _, exists := out[name]; exists {
				for {
					name = "redaction:" + strconv.Itoa(next)
					next++
					if _, exists := out[name]; !exists {
						break
					}
				}
			}
			out[name] = value
		}
	}
	return out
}

func Redact(text string, secrets map[string]string) string {
	values := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if s != "" {
			values = append(values, s)
		}
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, s := range values {
		text = strings.ReplaceAll(text, s, "[REDACTED]")
	}
	return text
}
func redactStep(step StepExecution, secrets map[string]string) StepExecution {
	if step.Lifecycle != nil {
		lifecycle := *step.Lifecycle
		lifecycle.OriginalError = Redact(lifecycle.OriginalError, secrets)
		lifecycle.Candidate, _ = redactValue(lifecycle.Candidate, secrets).(map[string]any)
		lifecycle.Verification = redactValue(lifecycle.Verification, secrets)
		if lifecycle.Verifications != nil {
			lifecycle.Verifications = make([]any, len(step.Lifecycle.Verifications))
			for i, verdict := range step.Lifecycle.Verifications {
				lifecycle.Verifications[i] = redactValue(verdict, secrets)
			}
		}
		lifecycle.Handlers = map[string][]StepExecution{}
		for kind, results := range step.Lifecycle.Handlers {
			for _, child := range results {
				lifecycle.Handlers[kind] = append(lifecycle.Handlers[kind], redactStep(child, secrets))
			}
		}
		step.Lifecycle = &lifecycle
	}
	step.Error = Redact(step.Error, secrets)
	step.Outputs, _ = redactValue(step.Outputs, secrets).(map[string]any)
	return step
}
func redactRun(run *Run, secrets map[string]string) *Run {
	safe := *run
	safe.Error = Redact(run.Error, secrets)
	safe.Outputs, _ = redactValue(run.Outputs, secrets).(map[string]any)
	safe.Jobs = map[string]JobExecution{}
	for id, job := range run.Jobs {
		job.Error = Redact(job.Error, secrets)
		if job.ChildJobs != nil {
			job.ChildJobs = redactRun(&Run{Jobs: job.ChildJobs}, secrets).Jobs
		}
		items := make([]IterationItemResult, len(job.Items))
		for i, item := range job.Items {
			item.Error = Redact(item.Error, secrets)
			if item.Jobs != nil {
				item.Jobs = redactRun(&Run{Jobs: item.Jobs}, secrets).Jobs
			}
			item.Outputs, _ = redactValue(item.Outputs, secrets).(map[string]any)
			items[i] = item
		}
		job.Items = items
		job.Outputs, _ = redactValue(job.Outputs, secrets).(map[string]any)
		steps := map[string]StepExecution{}
		for sid, step := range job.Steps {
			steps[sid] = redactStep(step, secrets)
		}
		job.Steps = steps
		history := make([]JobIteration, len(job.Iterations))
		for i, iteration := range job.Iterations {
			iteration.Error = Redact(iteration.Error, secrets)
			iteration.Outputs, _ = redactValue(iteration.Outputs, secrets).(map[string]any)
			iteration.Steps = map[string]StepExecution{}
			for sid, step := range job.Iterations[i].Steps {
				iteration.Steps[sid] = redactStep(step, secrets)
			}
			history[i] = iteration
		}
		job.Iterations = history
		safe.Jobs[id] = job
	}
	return &safe
}
func redactValue(value any, secrets map[string]string) any {
	switch v := value.(type) {
	case string:
		return Redact(v, secrets)
	case map[string]any:
		if v == nil {
			return map[string]any(nil)
		}
		out := map[string]any{}
		for k, x := range v {
			out[Redact(k, secrets)] = redactValue(x, secrets)
		}
		return out
	case []any:
		if v == nil {
			return []any(nil)
		}
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = redactValue(x, secrets)
		}
		return out
	}
	if value != nil {
		if _, number := value.(json.Number); number {
			return value
		}
		_, normalize := value.(json.Marshaler)
		switch reflect.TypeOf(value).Kind() {
		case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct, reflect.Pointer, reflect.String:
			normalize = true
		}
		if normalize {
			// Apply the same JSON representation the journal and API will emit,
			// including typed containers, struct tags and custom marshalers.
			encoded, err := json.Marshal(value)
			var decoded any
			if err != nil || decodeJSONWithNumbers(encoded, &decoded) != nil {
				return "[REDACTED]"
			}
			return redactValue(decoded, secrets)
		}
	}
	return value
}

type redactedStore struct {
	Journal
	secrets map[string]string
}

func (s redactedStore) Save(ctx context.Context, r *Run) error {
	safe := redactRun(r, s.secrets)
	if err := s.Journal.Save(ctx, safe); err != nil {
		return err
	}
	// The journal may reconcile a late input control while publishing an outcome.
	r.Status, r.Error, r.FailureClass, r.FinishedAt, r.Owner = safe.Status, safe.Error, safe.FailureClass, safe.FinishedAt, safe.Owner
	return nil
}
func (s redactedStore) Admit(ctx context.Context, r *Run, snap Snapshot) error {
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	var value any
	if err = decodeJSONWithNumbers(b, &value); err != nil {
		return err
	}
	safe, err := json.Marshal(redactValue(value, s.secrets))
	if err != nil {
		return err
	}
	// Definitions and nonsecret inputs must retain their exact meaning on resume.
	// Reject credential literals instead of silently modifying admitted resources.
	var original any
	if err = decodeJSONWithNumbers(b, &original); err != nil {
		return err
	}
	canonical, err := json.Marshal(original)
	if err != nil {
		return err
	}
	if string(canonical) != string(safe) {
		return fmt.Errorf("admission snapshot contains a credential literal; use secret/environment references")
	}
	return s.Journal.Admit(ctx, r, snap)
}
func (s redactedStore) Complete(ctx context.Context, a Attempt, r StepExecution) error {
	return s.Journal.Complete(ctx, redactAttempt(a, s.secrets), redactStep(r, s.secrets))
}

func RedactValue(value any, secrets map[string]string) any { return redactValue(value, secrets) }

type redactedError struct {
	cause error
	text  string
}

func (e redactedError) Error() string { return e.text }
func (e redactedError) Unwrap() error { return e.cause }
func RedactError(err error, secrets map[string]string) error {
	if err == nil {
		return nil
	}
	return redactedError{cause: err, text: Redact(err.Error(), secrets)}
}
func safeResult(run *Run, err error, secrets map[string]string) (*Run, error) {
	if run != nil {
		run = redactRun(run, secrets)
	}
	if err != nil {
		err = redactedError{cause: err, text: Redact(err.Error(), secrets)}
	}
	return run, err
}

func redactAttempt(a Attempt, secrets map[string]string) Attempt {
	if a.Conversation != nil {
		copy := *a.Conversation
		copy.Roles = append([]string(nil), copy.Roles...)
		copy.Sessions = make(map[string]string, len(a.Conversation.Sessions))
		for role, id := range a.Conversation.Sessions {
			copy.Sessions[role] = id
		}
		copy.Receipts = make(map[string]ConversationReceipt, len(a.Conversation.Receipts))
		for id, receipt := range a.Conversation.Receipts {
			receipt.Reply = append(json.RawMessage(nil), receipt.Reply...)
			copy.Receipts[id] = receipt
		}
		copy.Prompt = Redact(copy.Prompt, secrets)
		copy.Failure = Redact(copy.Failure, secrets)
		copy.Result = redactValue(copy.Result, secrets)
		copy.Queue = append([]ConversationDelivery(nil), copy.Queue...)
		for i := range copy.Queue {
			copy.Queue[i].Message = Redact(copy.Queue[i].Message, secrets)
		}
		copy.Transcript = append([]ConversationDelivery(nil), copy.Transcript...)
		for i := range copy.Transcript {
			copy.Transcript[i].Message = Redact(copy.Transcript[i].Message, secrets)
		}
		if copy.Active != nil {
			active := *copy.Active
			active.Message = Redact(active.Message, secrets)
			copy.Active = &active
		}
		a.Conversation = &copy
	}
	a.Result = redactStep(a.Result, secrets)
	a.TaskOutputs, _ = redactValue(a.TaskOutputs, secrets).(map[string]any)
	repairs := make([]map[string]any, len(a.RepairOutputs))
	for i, out := range a.RepairOutputs {
		repairs[i], _ = redactValue(out, secrets).(map[string]any)
	}
	a.RepairOutputs = repairs
	return a
}
func (s redactedStore) RecordAttempt(ctx context.Context, a Attempt) error {
	return s.Journal.RecordAttempt(ctx, redactAttempt(a, s.secrets))
}

// Compare decoded values so JSON escaping cannot conceal credential literals.
func containsCredential(value any, secrets map[string]string) (bool, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	var decoded any
	if err = decodeJSONWithNumbers(encoded, &decoded); err != nil {
		return false, err
	}
	canonical, err := json.Marshal(decoded)
	if err != nil {
		return false, err
	}
	safe, err := json.Marshal(redactValue(decoded, secrets))
	return string(canonical) != string(safe), err
}
