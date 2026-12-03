package workflows

// stepKind describes authoring structure, not execution authority. Consumers
// still validate conflicting fields, resolve dynamic values and admit effects.
type stepKind uint8

const (
	stepUnknown stepKind = iota
	stepBlock
	stepConversation
	stepContainerAction
	stepContainer
	stepCommand
	stepAgent
	stepRegisteredAction
	stepInputWait
	stepControllerAction
)

type stepDescriptor struct {
	Kind      stepKind
	Operation stepKind // The underlying operation, including for action-v1 helpers.
	Lifecycle bool
	Checklist bool
}

// describeStep is deliberately syntactic: it neither normalizes the source nor
// evaluates expressions. Wrappers do not change the underlying operation kind.
// Precedence selects a structural path; it does not make conflicting field
// combinations valid.
func describeStep(step Step) stepDescriptor {
	d := stepDescriptor{Lifecycle: hasLifecycle(step), Checklist: hasChecklist(step)}
	switch {
	case isDockerStep(step):
		d.Operation = stepContainer
	case len(step.Argv) > 0 || step.Run != "":
		d.Operation = stepCommand
	case step.Uses == "agent/run":
		d.Operation = stepAgent
	case isApplicationAction(step.Uses):
		d.Operation = stepRegisteredAction
	case step.Uses == "input/wait":
		d.Operation = stepInputWait
	case IsControllerAction(step.Uses):
		d.Operation = stepControllerAction
	}
	d.Kind = d.Operation
	switch {
	case step.Parallel != nil || step.Sequence != nil:
		d.Kind = stepBlock
	case step.Conversation != nil:
		d.Kind = stepConversation
	case step.Protocol == ContainerActionV1:
		d.Kind = stepContainerAction
	}
	return d
}

func (d stepDescriptor) inspectionBoundary() string {
	switch d.Kind {
	case stepBlock, stepConversation, stepAgent:
		return ""
	case stepContainerAction:
		return "container-action"
	case stepContainer:
		return "container"
	case stepCommand:
		return "command"
	case stepRegisteredAction:
		return "registered-action"
	case stepInputWait:
		return "external-input"
	default:
		return "orchestration"
	}
}
