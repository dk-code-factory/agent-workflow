package workflows

import "fmt"

type workflowClosureFailure struct {
	code string
	err  error
}

func (e *workflowClosureFailure) Error() string { return e.err.Error() }

// Keep source resolution before cycle/cache checks and source admission before
// the size limit, exactly as ordinary Load. Readers own parsing, definition
// admission and output expansion; this walk never discovers sources itself.
func loadWorkflowClosure(ref string, resolve func(string) (ResolvedRef, error), read func(ResolvedRef) (*Workflow, error), orderedJobs func(map[string]Job) []string, prepareJob func(*Workflow, Job) error) (map[string]*Workflow, error) {
	all, active := map[string]*Workflow{}, map[string]bool{}
	fail := func(code, format string, args ...any) error {
		return &workflowClosureFailure{code: code, err: fmt.Errorf(format, args...)}
	}
	var load func(string, int) error
	load = func(ref string, depth int) error {
		if depth > maxReusableWorkflowDepth {
			return fail("workflow_depth_limit", "reusable workflow depth exceeds %d", maxReusableWorkflowDepth)
		}
		resolved, err := resolve(ref)
		if err != nil {
			return err
		}
		ref = resolved.Canonical
		if active[ref] {
			return fail("workflow_cycle", "reusable workflow cycle at %s", ref)
		}
		if all[ref] != nil {
			return nil
		}
		w, err := read(resolved)
		if err != nil {
			return err
		}
		if len(all) >= maxWorkflowDefinitions {
			return fail("workflow_closure_limit", "workflow closure exceeds %d definitions", maxWorkflowDefinitions)
		}
		active[ref], all[ref] = true, w
		visit := func(job Job) error {
			if prepareJob != nil {
				if err := prepareJob(w, job); err != nil {
					return err
				}
			}
			if job.Uses != "" {
				if err := load(job.Uses, depth+1); err != nil {
					return err
				}
				canonical, _ := CanonicalLocalRef(job.Uses)
				if all[canonical].On.WorkflowCall == nil {
					return fail("missing_workflow_call", "%s must declare on.workflow_call", canonical)
				}
			}
			return nil
		}
		if orderedJobs == nil {
			for _, job := range w.Jobs {
				if err := visit(job); err != nil {
					return err
				}
			}
		} else {
			for _, id := range orderedJobs(w.Jobs) {
				if err := visit(w.Jobs[id]); err != nil {
					return err
				}
			}
		}
		active[ref] = false
		return nil
	}
	if err := load(ref, 0); err != nil {
		return nil, err
	}
	return all, nil
}
