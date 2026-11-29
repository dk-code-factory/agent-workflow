package workflows

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	expressionPattern    = regexp.MustCompile(`\$\{\{\s*([^}]+?)\s*\}\}`)
	decimalNumberPattern = regexp.MustCompile(
		`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`,
	)
)

type expressionContext struct {
	nativePlanInputs  *nativePlanInputMaterialization
	skillText         *nativePlanSkillTextContext
	Package           map[string]any
	CredentialAliases map[string]string
	Hook              bool
	NoShellEvent      bool
	Literal           bool
	Failed            map[string]any
	Error             map[string]any
	Item              any
	Ordered           bool
	Attempt           *Attempt
	RunID             string
	JobID             string
	IterationNumber   int
	Metadata          map[string]any
	Iteration         map[string]any
	Inputs            map[string]any
	Private           map[string]any
	Secrets           map[string]string
	Event             map[string]any
	Steps             map[string]StepExecution
	Needs             map[string]JobExecution
	Jobs              map[string]JobExecution
	Delivery          Delivery
	Session           string
}

func renderValue(value any, ctx expressionContext) (any, error) {
	if ctx.nativePlanInputs != nil {
		if err := ctx.nativePlanInputs.value(value); err != nil {
			return nil, err
		}
	}
	switch v := value.(type) {
	case string:
		return renderString(v, ctx)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, err := range constructionKeys(v, nativePlanInputCheck(ctx.nativePlanInputs)) {
			if err != nil {
				return nil, err
			}
			rendered, err := renderValue(v[key], ctx)
			if err != nil {
				return nil, err
			}
			out[key] = rendered
		}
		return out, nil
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			rendered, err := renderValue(item, ctx)
			if err != nil {
				return nil, err
			}
			out = append(out, rendered)
		}
		return out, nil
	default:
		return value, nil
	}
}

func renderMap(values map[string]any, ctx expressionContext) (map[string]any, error) {
	out := make(map[string]any, len(values))
	for key, value := range values {
		rendered, err := renderValue(value, ctx)
		if err != nil {
			return nil, err
		}
		out[key] = rendered
	}
	return out, nil
}

func renderString(input string, ctx expressionContext) (any, error) {
	if ctx.nativePlanInputs != nil {
		if err := ctx.nativePlanInputs.check(); err != nil {
			return nil, err
		}
	}
	if ctx.Literal {
		if ctx.nativePlanInputs != nil {
			if err := ctx.nativePlanInputs.take(int64(len(input)) + 64); err != nil {
				return nil, err
			}
		}
		return input, nil
	}
	matches := expressionPattern.FindAllStringSubmatch(input, -1)
	if len(matches) == 0 {
		if ctx.nativePlanInputs != nil {
			if err := ctx.nativePlanInputs.take(int64(len(input)) + 64); err != nil {
				return nil, err
			}
		}
		return input, nil
	}
	if len(matches) == 1 && strings.TrimSpace(matches[0][0]) == strings.TrimSpace(input) {
		value, err := evalExpression(matches[0][1], ctx)
		if err != nil {
			return nil, err
		}
		if ctx.nativePlanInputs != nil {
			return ctx.nativePlanInputs.clone(value)
		}
		return cloneJSONValue(value), nil
	}
	if ctx.nativePlanInputs != nil {
		if err := ctx.nativePlanInputs.interpolation(input, matches, ctx); err != nil {
			return nil, err
		}
	}
	var firstErr error
	out := expressionPattern.ReplaceAllStringFunc(input, func(match string) string {
		if firstErr != nil {
			return ""
		}
		if ctx.nativePlanInputs != nil {
			if err := ctx.nativePlanInputs.check(); err != nil {
				firstErr = err
				return ""
			}
		}
		sub := expressionPattern.FindStringSubmatch(match)
		value, err := evalExpression(sub[1], ctx)
		if err != nil {
			firstErr = err
			return ""
		}
		return fmt.Sprint(value)
	})
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func evalIf(expr string, ctx expressionContext) (bool, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true, nil
	}
	if strings.HasPrefix(expr, "${{") && strings.HasSuffix(expr, "}}") {
		expr = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, "${{"), "}}"))
	}
	value, err := evalExpression(expr, ctx)
	if err != nil {
		return false, err
	}
	return truthy(value), nil
}

func evalExpression(expr string, ctx expressionContext) (any, error) {
	expr = strings.TrimSpace(expr)
	if terms, ok := splitExpressionLogical(expr, " or "); ok {
		for _, term := range terms {
			value, err := evalExpression(term, ctx)
			if err != nil {
				return nil, err
			}
			if truthy(value) {
				return true, nil
			}
		}
		return false, nil
	}
	if terms, ok := splitExpressionLogical(expr, " and "); ok {
		for _, term := range terms {
			value, err := evalExpression(term, ctx)
			if err != nil {
				return nil, err
			}
			if !truthy(value) {
				return false, nil
			}
		}
		return true, nil
	}
	for _, op := range []string{" == ", " != ", " >= ", " <= ", " > ", " < "} {
		if idx := strings.Index(expr, op); idx >= 0 {
			left, err := evalComparisonOperand(expr[:idx], ctx)
			if err != nil {
				return nil, err
			}
			right, err := evalComparisonOperand(expr[idx+len(op):], ctx)
			if err != nil {
				return nil, err
			}
			return compareValues(left, strings.TrimSpace(op), right), nil
		}
	}
	if strings.HasPrefix(expr, "not ") {
		value, err := evalExpression(strings.TrimSpace(strings.TrimPrefix(expr, "not ")), ctx)
		if err != nil {
			return nil, err
		}
		return !truthy(value), nil
	}
	if strings.HasPrefix(expr, "'") && strings.HasSuffix(expr, "'") && len(expr) >= 2 {
		return strings.Trim(expr, "'"), nil
	}
	if strings.HasPrefix(expr, `"`) && strings.HasSuffix(expr, `"`) && len(expr) >= 2 {
		return strings.Trim(expr, `"`), nil
	}
	switch expr {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null":
		return nil, nil
	}
	if n, err := strconv.ParseFloat(expr, 64); err == nil {
		return n, nil
	}
	return lookupPath(expr, ctx)
}

// splitExpressionLogical ignores operators inside quoted operands. Splitting OR
// before AND gives AND precedence, and evaluation short-circuits both operators.
func splitExpressionLogical(expression, operator string) ([]string, bool) {
	var (
		parts   []string
		start   int
		quote   byte
		escaped bool
	)
	for index := 0; index < len(expression); index++ {
		character := expression[index]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if character == '\\' {
				escaped = true
				continue
			}
			if character == quote {
				quote = 0
			}
			continue
		}
		if character == '\'' || character == '"' {
			quote = character
			continue
		}
		if strings.HasPrefix(expression[index:], operator) {
			parts = append(parts, strings.TrimSpace(expression[start:index]))
			index += len(operator) - 1
			start = index + 1
		}
	}
	if len(parts) == 0 {
		return nil, false
	}
	parts = append(parts, strings.TrimSpace(expression[start:]))
	return parts, true
}

func evalComparisonOperand(expr string, ctx expressionContext) (any, error) {
	expr = strings.TrimSpace(expr)
	if decimalNumberPattern.MatchString(expr) {
		return json.Number(expr), nil
	}
	return evalExpression(expr, ctx)
}

func lookupPath(path string, ctx expressionContext) (any, error) {
	parts := strings.Split(strings.TrimSpace(path), ".")
	if len(parts) == 0 || parts[0] == "" {
		return nil, fmt.Errorf("empty expression")
	}
	var cur any
	switch parts[0] {
	case "failed":
		cur = ctx.Failed
	case "error":
		cur = ctx.Error
	case "item":
		cur = ctx.Item
	case "iteration":
		cur = ctx.Iteration
	case "package":
		cur = ctx.Package
	case "inputs":
		cur = ctx.Inputs
	case "private":
		cur = ctx.Private
	case "secrets":
		cur = stringMapAny(ctx.Secrets)
	case "event":
		if ctx.NoShellEvent {
			return nil, fmt.Errorf("script hooks receive event JSON on stdin; event interpolation into shell scripts is unsupported")
		}
		cur = ctx.Event
	case "steps":
		if len(parts) < 2 {
			return nil, fmt.Errorf("step id is required")
		}
		step, ok := ctx.Steps[parts[1]]
		if !ok {
			return nil, fmt.Errorf("step %q not found", parts[1])
		}
		if value, handled, err := lookupStepFailure(path, step, parts[2:]); handled {
			return value, err
		}
		if len(parts) > 2 && parts[2] != "" && !legacyStepField(parts[2]) {
			return lookupStepResult(path, step, parts[2:])
		}
		cur = map[string]any{"outputs": step.Outputs, "status": step.Status, "error": step.Error}
		parts = append([]string{parts[0]}, parts[2:]...)
	case "needs":
		if len(parts) < 2 {
			return nil, fmt.Errorf("needed job id is required")
		}
		job, ok := ctx.Needs[parts[1]]
		if !ok {
			return nil, fmt.Errorf("needed job %q not found", parts[1])
		}
		if len(parts) > 2 && parts[2] == "steps" {
			return lookupJobStepResult(path, job, parts[3:])
		}
		cur = map[string]any{"outputs": job.Outputs, "status": job.Status, "error": job.Error, "items": iterationItemsValue(job.Items), "complete": job.Complete}
		parts = append([]string{parts[0]}, parts[2:]...)
	case "jobs":
		if len(parts) < 2 {
			return nil, fmt.Errorf("job id is required")
		}
		job, ok := ctx.Jobs[parts[1]]
		if !ok {
			return nil, fmt.Errorf("job %q not found", parts[1])
		}
		if len(parts) > 2 && parts[2] == "steps" {
			return lookupJobStepResult(path, job, parts[3:])
		}
		cur = map[string]any{"outputs": job.Outputs, "status": job.Status, "error": job.Error, "items": iterationItemsValue(job.Items), "complete": job.Complete}
		parts = append([]string{parts[0]}, parts[2:]...)
	case "delivery":
		cur = deliveryMap(ctx.Delivery)
	case "session":
		cur = ctx.Session
	default:
		return nil, fmt.Errorf("unknown expression root %q", parts[0])
	}
	for _, part := range parts[1:] {
		if part == "" {
			continue
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("cannot access %q on non-object", part)
		}
		cur, ok = obj[part]
		if !ok {
			return nil, nil
		}
	}
	return cur, nil
}

func legacyStepField(field string) bool {
	return field == "outputs" || field == "status" || field == "error"
}

func lookupJobStepResult(path string, job JobExecution, parts []string) (any, error) {
	if len(parts) < 2 {
		return nil, fmt.Errorf("%s: step id and result field are required", path)
	}
	step, ok := job.Steps[parts[0]]
	if !ok {
		return nil, fmt.Errorf("%s: completed step %q not found", path, parts[0])
	}
	return lookupStepResult(path, step, parts[1:])
}

// Aliases are views of retained results, never separately persisted values.
// Metadata keeps its legacy meaning even when a structured result has the same key.
func lookupStepResult(path string, step StepExecution, parts []string) (any, error) {
	if value, handled, err := lookupStepFailure(path, step, parts); handled {
		return value, err
	}
	var value any
	if legacyStepField(parts[0]) {
		value = map[string]any{"outputs": step.Outputs, "status": step.Status, "error": step.Error}
	} else {
		if step.Status != RunStatusSucceeded {
			return nil, fmt.Errorf("%s: result unavailable for step %q with status %q", path, step.ID, step.Status)
		}
		if parts[0] == "text" {
			value = map[string]any{"text": step.Outputs["text"]}
			if _, ok := step.Outputs["text"]; !ok {
				return nil, fmt.Errorf("%s: step has no text result", path)
			}
		} else {
			value, _ = step.Outputs["structured"].(map[string]any)
		}
	}
	for _, part := range parts {
		object, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: cannot access result field %q on non-object", path, part)
		}
		value, ok = object[part]
		if !ok {
			return nil, fmt.Errorf("%s: result field %q not found", path, part)
		}
	}
	return value, nil
}

// Failure classifications belong to the engine even when a provider's
// structured output uses the same names. Explicit fields leave the legacy
// whole-step metadata object unchanged.
func lookupStepFailure(path string, step StepExecution, parts []string) (any, bool, error) {
	if len(parts) == 0 || parts[0] != "failure_class" && parts[0] != "unsafe_failure_class" {
		return nil, false, nil
	}
	if len(parts) != 1 {
		return nil, true, fmt.Errorf("%s: failure classification is a string", path)
	}
	if parts[0] == "unsafe_failure_class" {
		return step.UnsafeFailureClass, true, nil
	}
	return step.FailureClass, true, nil
}

func stringMapAny(values map[string]string) map[string]any {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func compareValues(left any, op string, right any) bool {
	if leftNumber, leftIsNumber := asNumericDecimal(left); leftIsNumber {
		if rightNumber, rightIsNumber := asNumericDecimal(right); rightIsNumber {
			comparison := leftNumber.compare(rightNumber)
			switch op {
			case "==":
				return comparison == 0
			case "!=":
				return comparison != 0
			case ">":
				return comparison > 0
			case ">=":
				return comparison >= 0
			case "<":
				return comparison < 0
			case "<=":
				return comparison <= 0
			}
		}
	}

	switch op {
	case "==", "!=":
		equal := fmt.Sprint(left) == fmt.Sprint(right)
		if op == "!=" {
			return !equal
		}
		return equal
	case ">", ">=", "<", "<=":
		lf, lok := asFloat(left)
		rf, rok := asFloat(right)
		if !lok || !rok {
			return false
		}
		switch op {
		case ">":
			return lf > rf
		case ">=":
			return lf >= rf
		case "<":
			return lf < rf
		case "<=":
			return lf <= rf
		}
	}
	return false
}

func asNumericDecimal(value any) (schemaDecimal, bool) {
	switch value.(type) {
	case int, int64, float64, json.Number:
		return parseSchemaDecimal(value)
	default:
		return schemaDecimal{}, false
	}
}

func asNumericFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		number, err := v.Float64()
		return number, err == nil
	default:
		return 0, false
	}
}

func asFloat(value any) (float64, bool) {
	if number, ok := asNumericFloat(value); ok {
		return number, true
	}
	switch v := value.(type) {
	case string:
		n, err := strconv.ParseFloat(v, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return strings.TrimSpace(v) != "" && v != "false"
	case int:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	case json.Number:
		number, ok := asNumericDecimal(v)
		return ok && number.sign != 0
	default:
		return true
	}
}

func deliveryMap(d Delivery) map[string]any {
	return map[string]any{
		"channel":             d.Channel,
		"chat_id":             d.ChatID,
		"topic_id":            d.TopicID,
		"thread_ts":           d.ThreadTS,
		"message_id":          d.MessageID,
		"reply_to_message_id": d.ReplyToMessageID,
		"reply_handles":       d.ReplyHandles,
	}
}

func wholeExpression(s string) bool {
	m := expressionPattern.FindAllString(s, -1)
	return len(m) == 1 && strings.TrimSpace(s) == m[0]
}
