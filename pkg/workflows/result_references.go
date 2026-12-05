package workflows

import (
	"fmt"
	"strings"
)

func validateResultReferences(w *Workflow) error {
	return validateResultReferencesWith(w, resolveNamedOutput)
}

func validateResultReferencesWith(w *Workflow, resolveOutput func(*Workflow, any) (any, error)) error {
	stepIndexes := make(map[string]map[string]bool, len(w.Jobs))
	dependencies := make(map[string]map[string]bool, len(w.Jobs))
	strictScopes := make(map[string]bool, len(w.Jobs))
	for id, job := range w.Jobs {
		strictScopes[id] = hasStepBlocks(job.Steps) || hasReusableSteps(job.Steps)
		indexes := make(map[string]bool)
		for _, step := range FlattenSteps(job.Steps) {
			indexes[step.ID] = true
		}
		stepIndexes[id] = indexes
		declared := make(map[string]bool, len(job.Needs))
		for _, dependency := range job.Needs {
			declared[dependency] = true
		}
		dependencies[id] = declared
	}
	check := func(value any, field, jobID string, available map[string]bool, bare bool) error {
		return walkResultReferences(value, bare, func(parts []string) error {
			if !newResultReference(parts) && !(len(parts) >= 2 && parts[0] == "steps" && strictScopes[jobID]) {
				return nil
			}
			fail := func(reason string) error { return fmt.Errorf("%s: %s: %s", field, strings.Join(parts, "."), reason) }
			producer, step, limit := jobID, "", available
			switch parts[0] {
			case "steps":
				if jobID == "" || len(available) == 0 {
					return fail("local step results are unavailable here")
				}
				step = parts[1]
			case "needs", "jobs":
				producer = parts[1]
				if parts[0] == "jobs" && jobID != "" {
					return fail("jobs results are only available in workflow_call outputs; use a declared needs dependency")
				}
				if parts[0] == "needs" {
					if jobID == "" || !dependencies[jobID][producer] {
						return fail("job is not a declared needs dependency")
					}
				}
				if len(parts) < 5 {
					return fail("step id and result field are required")
				}
				step = parts[3]
				limit = stepIndexes[producer]
			}
			job, ok := w.Jobs[producer]
			if !ok {
				return fail("producer job not found")
			}
			if job.Uses != "" {
				return fail("reusable workflow steps are private; use its declared outputs")
			}
			if stepIndexes[producer][step] {
				if !limit[step] {
					return fail("step result is unavailable before that step completes")
				}
				return nil
			}
			return fail("producer step not found")
		})
	}
	for id, job := range w.Jobs {
		prefix := "jobs." + id
		for field, value := range map[string]any{"if": job.If, "with": job.With, "secrets": job.Secrets} {
			if err := check(value, prefix+"."+field, id, nil, field == "if"); err != nil {
				return err
			}
		}
		if job.ForEach != nil {
			if text, ok := job.ForEach.Items.(string); ok {
				if err := check(text, prefix+".for-each.items", id, nil, false); err != nil {
					return err
				}
			}
			if err := check(job.ForEach.Key, prefix+".for-each.key", id, nil, true); err != nil {
				return err
			}
		}
		if job.Repeat != nil {
			if err := check(job.Repeat.MaxAttemptsExpression, prefix+".repeat.max-attempts", id, nil, false); err != nil {
				return err
			}
		}
		if job.ForEach != nil {
			if err := check(job.ForEach.ConcurrencyExpression, prefix+".for-each.concurrency", id, nil, false); err != nil {
				return err
			}
		}
		var handlers func([]Step, map[string]bool, string) error
		handlers = func(steps []Step, inherited map[string]bool, path string) error {
			local := copyStepScope(inherited)
			for index, source := range steps {
				sid := stepID(source, index)
				step, err := resolveReferenceStepWith(w, source, resolveOutput)
				if err != nil {
					return fmt.Errorf("%s.%s.with.output: %w", path, sid, err)
				}
				for field, value := range map[string]any{"input": step.Input, "env": step.Env, "if": step.If, "with": step.With, "argv": step.Argv, "run": step.Run, "working-directory": step.WorkingDirectory, "reuse-bindings": reuseBindings(step)} {
					if err := walkResultReferences(value, field == "if", func(parts []string) error {
						if len(parts) > 1 && parts[0] == "steps" {
							if !local[parts[1]] {
								return fmt.Errorf("%s.%s: step result %s unavailable before completion", path, field, parts[1])
							}
							return nil
						}
						if len(parts) > 0 && (parts[0] == "needs" || parts[0] == "jobs") {
							return check("${{ "+strings.Join(parts, ".")+" }}", path+"."+field, id, nil, false)
						}
						return nil
					}); err != nil {
						return err
					}
				}
				for _, entry := range []struct {
					name  string
					steps []Step
				}{{"onResult", step.OnResult}, {"onComplete", step.OnComplete}, {"onIncomplete", step.OnIncomplete}, {"onError", step.OnError}, {"onFailure", step.OnFailure}, {"finally", step.Finally}} {
					if err := handlers(entry.steps, local, path+"."+sid+"."+entry.name); err != nil {
						return err
					}
				}
				local[sid] = true
			}
			return nil
		}
		var inspect func([]Step, map[string]bool) error
		inspect = func(steps []Step, available map[string]bool) error {
			for _, source := range steps {
				sid := source.ID
				step, err := normalizeAgentStep(source)
				if err != nil {
					return err
				}
				with := step.With
				if (strings.HasPrefix(step.Uses, "agent/") || step.Conversation != nil) && step.With["output"] != nil {
					output, err := resolveOutput(w, step.With["output"])
					if err != nil {
						return fmt.Errorf("%s.steps.%s.with.output: %w", prefix, sid, err)
					}
					with = make(map[string]any, len(step.With))
					for key, value := range step.With {
						with[key] = value
					}
					with["output"] = output
				}
				for field, value := range map[string]any{"input": step.Input, "env": step.Env, "if": step.If, "with": with, "argv": step.Argv, "run": step.Run, "working-directory": step.WorkingDirectory, "prompt": conversationPrompt(step), "reuse-bindings": reuseBindings(step)} {
					if err := check(value, fmt.Sprintf("%s.steps.%s.%s", prefix, sid, field), id, available, field == "if"); err != nil {
						return err
					}
				}
				for _, entry := range []struct {
					name  string
					steps []Step
				}{{"onResult", step.OnResult}, {"onComplete", step.OnComplete}, {"onIncomplete", step.OnIncomplete}, {"onError", step.OnError}, {"onFailure", step.OnFailure}, {"finally", step.Finally}} {
					if err := handlers(entry.steps, available, prefix+".steps."+sid+"."+entry.name); err != nil {
						return err
					}
				}
				if source.Parallel != nil {
					for _, branch := range source.Parallel {
						branchAvailable := copyStepScope(available)
						if err := inspect([]Step{branch}, branchAvailable); err != nil {
							return err
						}
					}
					for _, descendant := range FlattenSteps(source.Parallel) {
						available[descendant.ID] = true
					}
				} else if source.Sequence != nil {
					if err := inspect(source.Sequence, available); err != nil {
						return err
					}
				}
				available[sid] = true
			}
			return nil
		}
		if err := inspect(identifiedSteps(job.Steps, ""), map[string]bool{}); err != nil {
			return err
		}
		for name, value := range job.Outputs {
			if err := check(value, prefix+".outputs."+name, id, stepIndexes[id], false); err != nil {
				return err
			}
		}
		if job.Repeat != nil {
			if err := check(job.Repeat.Until, prefix+".repeat.until", id, stepIndexes[id], true); err != nil {
				return err
			}
		}
	}
	if w.On.WorkflowCall != nil {
		for name, output := range w.On.WorkflowCall.Outputs {
			if err := check(output.Value, "on.workflow_call.outputs."+name+".value", "", nil, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveReferenceStep(w *Workflow, source Step) (Step, error) {
	return resolveReferenceStepWith(w, source, resolveNamedOutput)
}

func resolveReferenceStepWith(w *Workflow, source Step, resolveOutput func(*Workflow, any) (any, error)) (Step, error) {
	step, err := normalizeAgentStep(source)
	if err != nil {
		return step, err
	}
	if strings.HasPrefix(step.Uses, "agent/") && step.With["output"] != nil {
		output, err := resolveOutput(w, step.With["output"])
		if err != nil {
			return step, err
		}
		with := make(map[string]any, len(step.With))
		for key, value := range step.With {
			with[key] = value
		}
		with["output"] = output
		step.With = with
	}
	return step, nil
}

func newResultReference(parts []string) bool {
	return len(parts) >= 3 && (parts[0] == "steps" && parts[2] != "" && !legacyStepField(parts[2]) || (parts[0] == "needs" || parts[0] == "jobs") && parts[2] == "steps")
}

func walkResultReferences(value any, bare bool, check func([]string) error) error {
	switch value := value.(type) {
	case string:
		bodies := []string{}
		if bare {
			body := strings.TrimSpace(value)
			if strings.HasPrefix(body, "${{") && strings.HasSuffix(body, "}}") {
				body = strings.TrimSpace(body[3 : len(body)-2])
			}
			bodies = append(bodies, body)
		} else {
			for _, match := range expressionPattern.FindAllStringSubmatch(value, -1) {
				bodies = append(bodies, match[1])
			}
		}
		for _, body := range bodies {
			if err := walkResultExpression(body, check); err != nil {
				return err
			}
		}
	case map[string]string:
		for _, item := range value {
			if err := walkResultReferences(item, false, check); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, item := range value {
			if err := walkResultReferences(item, false, check); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range value {
			if err := walkResultReferences(item, false, check); err != nil {
				return err
			}
		}
	case []string:
		for _, item := range value {
			if err := walkResultReferences(item, false, check); err != nil {
				return err
			}
		}
	}
	return nil
}

// Follow the same operands used at execution, without input-sized recursion.
func walkResultExpression(expression string, check func([]string) error) error {
	nodes, _ := parseExpression(expression)
	for _, node := range nodes {
		if node.operator != "" {
			continue
		}
		body, _ := expressionNegations(expression[node.start:node.end])
		if err := check(strings.Split(body, ".")); err != nil {
			return err
		}
	}
	return nil
}
