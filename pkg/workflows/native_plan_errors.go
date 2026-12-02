package workflows

import "errors"

// ErrNativePlanExecutionDisabled identifies native-bound reads without an
// actual configured engine verifier. It does not classify invalid retained data.
var ErrNativePlanExecutionDisabled = errors.New("native_plan_execution_disabled")
