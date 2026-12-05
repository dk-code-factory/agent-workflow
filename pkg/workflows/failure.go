package workflows

import (
	"context"
	"errors"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/operational"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"io/fs"
	"os"
	"sort"
	"strings"

	"modernc.org/sqlite"
)

var errStepPersistence = errors.New("step journal storage persistence failed")

// structuredOutputFailure marks engine-generated validation diagnostics. Property
// names and rejected values are data, not storage or provider failure signals.
type structuredOutputFailure string

func (err structuredOutputFailure) Error() string { return string(err) }

func FailureClass(err error) string { return classifyFailure(err) }

func classifyFailure(err error) string {
	if err == nil {
		return ""
	}
	if retained, ok := err.(*retainedLifecycleFailure); ok {
		return retained.class
	}
	if _, ok := err.(structuredOutputFailure); ok {
		return "schema"
	}
	if errors.Is(err, errStepPersistence) {
		return "storage"
	}
	if errors.Is(err, errIterationBlocked) {
		return "iteration_blocked"
	}
	if errors.Is(err, ErrActionIntegrity) {
		return "action_integrity"
	}
	if errors.Is(err, process.ErrCleanup) {
		return "needs_attention"
	}
	if errors.Is(err, operational.ErrUnavailable) {
		return "prerequisite"
	}
	var storageErr *runtimeexec.StorageError
	if errors.As(err, &storageErr) {
		return "storage"
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return "storage"
	}
	// An aggregate's ordinary error must not hide an unsafe constituent failure.
	var causes []error
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes = joined.Unwrap()
	} else if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		causes = []error{wrapped.Unwrap()}
	}
	classes := make(map[string]bool, len(causes))
	for _, cause := range causes {
		class := classifyFailure(cause)
		if class != "canceled" && hardFailureClass(class) {
			return class
		}
		classes[class] = true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if cancellationOnly(err) {
		return "canceled"
	}
	if errors.Is(err, ErrProviderFailure) {
		return "provider_failure"
	}
	if errors.Is(err, ErrUsageExhausted) {
		return "usage_exhausted"
	}
	text := failureDiagnosticText(err)
	switch {
	case classes["authentication"], authenticationDiagnostic(text):
		return "authentication"
	case strings.Contains(text, "database"), strings.Contains(text, "sqlite"), strings.Contains(text, "disk"), strings.Contains(text, "storage"):
		return "storage"
	case strings.Contains(text, "explicit --retry"), strings.Contains(text, "uncertain"), strings.Contains(text, "unexpected remote"), strings.Contains(text, "reconcil"):
		return "needs_attention"
	case classes["integration"], strings.Contains(text, "conflict"):
		return "integration"
	case classes["schema"], strings.Contains(text, "structured output"):
		return "schema"
	case classes["limit"], strings.Contains(text, "repeat exhausted"), strings.Contains(text, "limit"), strings.Contains(text, "budget"):
		return "limit"
	case classes["command"], strings.Contains(text, "command failed"):
		return "command"
	}
	return "execution"
}

// Schema diagnostics and paths contain data, not provider failure signals. A
// property name or temporary path cannot establish authentication or storage
// failure. Preserve independent wrapper messages, sibling errors and errno text.
func failureDiagnosticText(err error) string {
	text := err.Error()
	var sanitize func(error)
	sanitize = func(cause error) {
		// Redaction changes the display text while retaining the original error
		// tree. Classify that tree so schema masking does not depend on a raw
		// diagnostic still occurring verbatim in the redacted message.
		if redacted, ok := cause.(redactedError); ok {
			text = strings.ReplaceAll(text, redacted.Error(), failureDiagnosticText(redacted.cause))
			return
		}
		if _, ok := cause.(structuredOutputFailure); ok {
			text = strings.ReplaceAll(text, cause.Error(), "structured output")
			return
		}
		if retained, ok := cause.(*retainedLifecycleFailure); ok && retained.class == "schema" {
			text = strings.ReplaceAll(text, cause.Error(), "structured output")
			return
		}
		if path, ok := cause.(*fs.PathError); ok {
			text = strings.ReplaceAll(text, path.Error(), path.Op+": "+path.Err.Error())
		}
		if link, ok := cause.(*os.LinkError); ok {
			text = strings.ReplaceAll(text, link.Error(), link.Op+": "+link.Err.Error())
		}
		if joined, ok := cause.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				if child != nil {
					sanitize(child)
				}
			}
		} else if wrapped, ok := cause.(interface{ Unwrap() error }); ok && wrapped.Unwrap() != nil {
			sanitize(wrapped.Unwrap())
		}
	}
	sanitize(err)
	return strings.ToLower(text)
}

func authenticationDiagnostic(text string) bool {
	return strings.Contains(text, "401") || strings.Contains(text, "authentication") || strings.Contains(text, "credential") || strings.Contains(text, "oauth")
}

// cancellationOnly distinguishes an interrupted operation from independent
// failures joined with its cancellation. Wrappers retain their normal identity;
// every branch of an aggregate must be cancellation before diagnostics may clear.
func cancellationOnly(err error) bool { return onlyError(err, context.Canceled) }

// onlyError permits clearing a known signal only when every aggregate branch
// is that signal. Match its exact identity before unwrapping: pause denial
// itself wraps the broader external-input conflict family.
func onlyError(err, target error) bool {
	if err == nil {
		return false
	}
	if err == target {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		found := false
		for _, cause := range joined.Unwrap() {
			if cause == nil {
				continue
			}
			found = true
			if !onlyError(cause, target) {
				return false
			}
		}
		return found
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return onlyError(wrapped.Unwrap(), target)
	}
	return errors.Is(err, target)
}

// executionFailureStatus arbitrates errors before their owning step or job is
// persisted. A canceled context cannot turn a genuine returned failure into a
// canceled result that aggregation would discard. The enclosing run still
// publishes canceled status when its deadline expires.
func executionFailureStatus(ctx context.Context, err error) string {
	if errors.Is(err, process.ErrCleanup) || errors.Is(err, operational.ErrUnavailable) || errors.Is(err, ErrActionIntegrity) {
		return RunStatusNeedsAttention
	}
	if ctx.Err() != nil && contextFailureOnly(err) {
		return RunStatusCanceled
	}
	return RunStatusFailed
}

// A joined context interruption is still cancellation-only, whereas a joined
// provider, command, or storage error must survive job aggregation.
func contextFailureOnly(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		found := false
		for _, cause := range joined.Unwrap() {
			if cause == nil {
				continue
			}
			found = true
			if !contextFailureOnly(cause) {
				return false
			}
		}
		return found
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return contextFailureOnly(wrapped.Unwrap())
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func hardExecutionFailure(err error) bool {
	return unsafeFailureClass(err) != ""
}

// Admission considers cancellation in every branch without replacing the
// diagnostic for an independent failure joined with that cancellation.
func unsafeFailureClass(err error) string {
	if retained, ok := err.(*retainedLifecycleFailure); ok && retained.unsafeClass != "" {
		return retained.unsafeClass
	}
	if class := classifyFailure(err); hardFailureClass(class) {
		return class
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return ""
}

func hardFailureClass(class string) bool {
	switch class {
	case "action_integrity", "needs_attention", "prerequisite", "storage", "canceled", "iteration_blocked":
		return true
	}
	return false
}

func iterationPersistence(err error, ordered bool) error {
	if err == nil || !ordered {
		return err
	}
	return fmt.Errorf("%w: %w", errIterationBlocked, err)
}

// Older job checkpoints predate the job-level admission class. Recover the
// independent cancellation guard from retained step and reusable-job evidence.
func retainedJobUnsafeClass(job JobExecution) string {
	if job.UnsafeFailureClass != "" {
		return job.UnsafeFailureClass
	}
	for _, step := range job.Steps {
		if retainedStepCancellation(step) {
			return "canceled"
		}
	}
	for _, child := range job.ChildJobs {
		if retainedJobUnsafeClass(child) == "canceled" {
			return "canceled"
		}
	}
	for _, item := range job.Items {
		for _, child := range item.Jobs {
			if retainedJobUnsafeClass(child) == "canceled" {
				return "canceled"
			}
		}
	}
	for _, iteration := range job.Iterations {
		for _, step := range iteration.Steps {
			if retainedStepCancellation(step) {
				return "canceled"
			}
		}
	}
	return ""
}

func retainedStepCancellation(step StepExecution) bool {
	if step.Status == RunStatusSucceeded || step.Status == RunStatusSkipped {
		return false
	}
	if step.UnsafeFailureClass == "canceled" || step.FailureClass == "canceled" {
		return true
	}
	if step.Lifecycle != nil {
		for _, handlers := range step.Lifecycle.Handlers {
			for _, handler := range handlers {
				if retainedStepCancellation(handler) {
					return true
				}
			}
		}
	}
	return false
}

// Worker authorization policy is broader than shared execution admission. Keep
// its independent evidence explicitly rather than re-reading schema diagnostics.
func retainedJobWorkerUnsafeClass(job JobExecution) string {
	if job.WorkerUnsafeFailureClass != "" {
		return job.WorkerUnsafeFailureClass
	}
	// Older records have no worker-policy summary. An independently retained
	// non-schema failure still supplies its own diagnostic evidence. The main
	// schema error may contain arbitrary property names or combined messages.
	legacyClass := func(status, class, unsafeClass, message string) string {
		if status == RunStatusSucceeded || status == RunStatusSkipped || class == "" || class == "schema" || message == "" {
			return ""
		}
		return unsafeWorkerFailureClass(lifecycleError(StepExecution{Status: status, FailureClass: class, UnsafeFailureClass: unsafeClass, Error: message}))
	}
	if class := legacyClass(job.Status, job.FailureClass, job.UnsafeFailureClass, job.Error); class != "" {
		return class
	}
	var stepClass func(StepExecution) string
	stepClass = func(step StepExecution) string {
		if step.Status == RunStatusSucceeded || step.Status == RunStatusSkipped {
			return ""
		}
		if step.WorkerUnsafeFailureClass != "" {
			return step.WorkerUnsafeFailureClass
		}
		if class := legacyClass(step.Status, step.FailureClass, step.UnsafeFailureClass, step.Error); class != "" {
			return class
		}
		if step.Lifecycle != nil {
			for _, handlers := range step.Lifecycle.Handlers {
				for _, handler := range handlers {
					if class := stepClass(handler); class != "" {
						return class
					}
				}
			}
		}
		return ""
	}
	for _, step := range job.Steps {
		if class := stepClass(step); class != "" {
			return class
		}
	}
	for _, child := range job.ChildJobs {
		if class := retainedJobWorkerUnsafeClass(child); class != "" {
			return class
		}
	}
	for _, item := range job.Items {
		for _, child := range item.Jobs {
			if class := retainedJobWorkerUnsafeClass(child); class != "" {
				return class
			}
		}
	}
	for _, iteration := range job.Iterations {
		for _, step := range iteration.Steps {
			if class := stepClass(step); class != "" {
				return class
			}
		}
	}
	return ""
}

// Preserve independently typed causes, not identities inferred from a diagnostic
// class such as needs_attention: plain uncertainty is not process cleanup.
var failureIdentitySentinels = []struct {
	kind  string
	cause error
}{
	{"cleanup", process.ErrCleanup},
	{"integrity", ErrActionIntegrity},
	{"prerequisite", operational.ErrUnavailable},
	{"persistence", errStepPersistence},
	{"iteration", errIterationBlocked},
	{"canceled", context.Canceled},
	{"deadline", context.DeadlineExceeded},
	{"provider", ErrProviderFailure},
	{"usage", ErrUsageExhausted},
}

func failureIdentities(err error) []string {
	var kinds []string
	for _, signal := range failureIdentitySentinels {
		if errors.Is(err, signal.cause) {
			kinds = append(kinds, signal.kind)
		}
	}
	var storage *runtimeexec.StorageError
	if errors.As(err, &storage) {
		kinds = append(kinds, "runtime_storage")
	}
	return kinds
}

func restoreFailureIdentities(kinds []string) error {
	var cause error
	for _, kind := range kinds {
		for _, signal := range failureIdentitySentinels {
			if kind == signal.kind {
				cause = errors.Join(cause, signal.cause)
			}
		}
		if kind == "runtime_storage" {
			cause = errors.Join(cause, &runtimeexec.StorageError{Err: errors.New("retained runtime storage failure")})
		}
	}
	return cause
}

// A job summary may predate an independently retained step or child checkpoint.
// Restore only explicit identities; diagnostic text cannot establish these causes.
func retainedJobFailureIdentities(job JobExecution) []string {
	if len(job.FailureIdentities) != 0 {
		return job.FailureIdentities
	}
	var kinds []string
	add := func(values []string) {
		for _, value := range values {
			found := false
			for _, existing := range kinds {
				found = found || existing == value
			}
			if !found {
				kinds = append(kinds, value)
			}
		}
	}
	var stepIdentities func(StepExecution)
	stepIdentities = func(step StepExecution) {
		if step.Status == RunStatusSucceeded || step.Status == RunStatusSkipped {
			return
		}
		add(step.FailureIdentities)
		if step.Lifecycle != nil {
			for _, handlers := range step.Lifecycle.Handlers {
				for _, handler := range handlers {
					stepIdentities(handler)
				}
			}
		}
	}
	for _, step := range job.Steps {
		stepIdentities(step)
	}
	for _, child := range job.ChildJobs {
		add(retainedJobFailureIdentities(child))
	}
	for _, item := range job.Items {
		for _, child := range item.Jobs {
			add(retainedJobFailureIdentities(child))
		}
	}
	for _, iteration := range job.Iterations {
		for _, step := range iteration.Steps {
			stepIdentities(step)
		}
	}
	sort.Strings(kinds)
	return kinds
}
