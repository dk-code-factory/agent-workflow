package workflows

import "fmt"

// Select only an actual committed direct dependency, from independently
// verified checkpoint bytes and one consistent private journal frame.
func selectSelectedNativeDependency(view *helperNativeContinuationView, attempts map[string]*Attempt) (*Attempt, string, error) {
	current := view.current
	fail := func() (*Attempt, string, error) {
		return nil, "", fmt.Errorf("native dependency has no unique committed direct occurrence")
	}
	run, snap, err := view.checkpoint(current.OriginalAction.RunID)
	if err != nil {
		return nil, "", err
	}
	workflow := snap.Definitions[run.WorkflowRef]
	if workflow == nil {
		return fail()
	}
	job, ok := workflow.Jobs[current.OriginalAction.JobID]
	if !ok || job.Uses != "" || job.ForEach != nil {
		return fail()
	}
	helper := false
	for _, step := range job.Steps {
		if step.ID == current.OriginalAction.StepID && step.Protocol == ContainerActionV1 {
			helper = true
		}
	}
	if !helper {
		return fail()
	}
	actualHelper := attempts[current.OriginalAction.AttemptID]
	if actualHelper == nil {
		return fail()
	}
	if actualHelper.ID != current.OriginalAction.AttemptID || actualHelper.RunID != run.ID || actualHelper.JobID != current.OriginalAction.JobID || actualHelper.StepID != current.OriginalAction.StepID || actualHelper.Iteration != current.OriginalAction.Iteration || actualHelper.Number != current.OriginalAction.Attempt {
		return fail()
	}
	var selected *Attempt
	coordinate := ""
	for _, name := range job.Needs {
		declared, ok := workflow.Jobs[name]
		if !ok || declared.Uses != "" || declared.ForEach != nil {
			return fail()
		}
		result, ok := run.Jobs[name]
		if !ok {
			return fail()
		}
		if result.Status == RunStatusSkipped {
			continue
		}
		if result.ID != name || result.Status != RunStatusSucceeded || result.Error != "" || result.ChildRunID != "" || result.UnsafeFailureClass != "" || result.WorkerUnsafeFailureClass != "" || len(result.Items) != 0 || len(result.Iterations) == 0 {
			return fail()
		}
		last := result.Iterations[len(result.Iterations)-1]
		if last.Number < 1 || last.Status != result.Status || actionHash(last.Steps) != actionHash(result.Steps) {
			return fail()
		}
		for i, iteration := range result.Iterations {
			if iteration.Number != i+1 {
				return fail()
			}
		}
		for _, step := range declared.Steps {
			if step.Uses != "agent/run" {
				continue
			}
			execution, ok := result.Steps[step.ID]
			if !ok {
				return fail()
			}
			if execution.Status == RunStatusSkipped {
				continue
			}
			if execution.ID != step.ID || execution.Status != RunStatusSucceeded || execution.AttemptID == "" || execution.Error != "" || execution.UnsafeFailureClass != "" || execution.WorkerUnsafeFailureClass != "" || execution.Lifecycle != nil {
				return fail()
			}
			original := attempts[execution.AttemptID]
			if original == nil || original.RunID != run.ID || original.JobID != name || original.StepID != step.ID || original.Iteration != last.Number || original.Status != RunStatusSucceeded || original.AgentTask == nil || original.Result.AttemptID != execution.AttemptID || actionHash(original.Result) != actionHash(execution) || selected != nil {
				return fail()
			}
			selected = original
			coordinate = fmt.Sprintf("%s/jobs/%s/steps/%s", run.WorkflowRef, name, step.ID)
		}
	}
	if selected == nil {
		return fail()
	}
	return selected, coordinate, nil
}
