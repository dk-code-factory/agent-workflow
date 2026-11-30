package workflows

import (
	"context"
	"sync"
)

// Bound executors may run independent jobs concurrently. The renderer/cache
// owner remains request-wide; serialize its construction operations without
// holding the lock across runtime admission, preflight or durable storage.
type nativeBoundSkillText struct {
	mu    sync.Mutex
	owner *nativePlanSkillText
}

func newNativeBoundSkillText(ctx context.Context) *nativeBoundSkillText {
	return &nativeBoundSkillText{owner: newNativePlanSkillText(ctx)}
}
func (b *nativeBoundSkillText) newContext(inputs map[string]any) (*nativePlanSkillTextContext, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.owner.newContext(inputs)
}
func (e *Executor) buildAdmittedSkillInvocation(step Step, w *Workflow, binding *SkillBinding, selection *SkillSelection, ec expressionContext) (*SkillInvocation, error) {
	if ec.skillText != nil && e.nativePlanText != nil {
		e.nativePlanText.mu.Lock()
		defer e.nativePlanText.mu.Unlock()
	}
	if ec.skillText != nil {
		copy := *binding
		if binding.Assets != nil {
			assets := *binding.Assets
			copy.Assets = &assets
		}
		binding = &copy
	}
	return buildSkillInvocation(step, w, binding, selection, ec, func() (string, error) {
		if ec.skillText != nil {
			// Use the actual shared authored/rendered text guard before the cached
			// request-wide join. The declared base has its independent source bound.
			value, err := skillInvocationWorkspaceText(step, ec)
			if err != nil {
				return "", err
			}
			return ec.skillText.workspace(e.WorkspaceDir, value)
		}
		return skillInvocationWorkspace(e.WorkspaceDir, step, ec)
	})
}

// Every string in the bound selected invocation is a reference in the existing
// text table, including child/resource controls. Ordinary worker JSON is full.
func nativeSnapshotSkillStrings(plan *SkillInvocation, transform func(string) (string, error)) error {
	fields := []*string{&plan.Occurrence, &plan.Workspace, &plan.ResolvedEffort, &plan.ID, &plan.Arguments, &plan.Model, &plan.Effort, &plan.Profile}
	for i := range plan.Resources {
		fields = append(fields, &plan.Resources[i])
	}
	for i := range plan.EffectiveTools {
		fields = append(fields, &plan.EffectiveTools[i])
	}
	for i := range plan.Children {
		child := &plan.Children[i]
		fields = append(fields, &child.Name, &child.Type, &child.Prompt, &child.Description, &child.Model, &child.Effort)
		for j := range child.Tools {
			fields = append(fields, &child.Tools[j])
		}
		for j := range child.Resources {
			fields = append(fields, &child.Resources[j])
		}
	}
	for _, field := range fields {
		value, err := transform(*field)
		if err != nil {
			return err
		}
		*field = value
	}
	return nil
}
