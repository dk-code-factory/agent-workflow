package workflows

// lifecycleStepDefaultControls selects defaults without materializing author
// data. The executor copies inherited data before assigning it to a child.
func lifecycleStepDefaultControls(step Step, parentOutput any, kind string) (input, output any) {
	input, output = step.With["input"], step.With["output"]
	if step.Uses == "agent/run" && input == nil {
		input = "${{ event }}"
	}
	if step.Uses == "agent/run" && (kind == "onError" || kind == "onIncomplete") && output == nil && parentOutput != nil {
		output = parentOutput
	}
	if kind == "onResult" && output == nil {
		output = verdictOutput()
	}
	return input, output
}

func lifecycleStepControls(step Step, parentOutput any, kind string) Step {
	if step.With == nil {
		step.With = map[string]any{}
	} else {
		step.With = cloneJSONMap(step.With)
	}
	input, output := lifecycleStepDefaultControls(step, parentOutput, kind)
	if step.With["input"] == nil && input != nil {
		step.With["input"] = input
	}
	if step.With["output"] == nil && output != nil {
		if step.Uses == "agent/run" && (kind == "onError" || kind == "onIncomplete") && parentOutput != nil {
			output = cloneJSONValue(output)
		}
		step.With["output"] = output
	}
	return step
}
