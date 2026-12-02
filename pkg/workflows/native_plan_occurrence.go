package workflows

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

func nativePlanKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// Closure references are workspace-relative, exactly as Executor.Load resolves
// job.Uses. They are never joined relative to the calling workflow directory.
func nativePlanClosure(ctx context.Context, files map[string][]byte, entry string, validation *nativePlanValidation) (map[string]*Workflow, error) {
	all, err := loadWorkflowClosure(entry, func(ref string) (ResolvedRef, error) {
		if err := ctx.Err(); err != nil {
			return ResolvedRef{}, err
		}
		canonical, err := CanonicalLocalRef(ref)
		if err != nil {
			return ResolvedRef{}, fmt.Errorf("invalid_workflow_reference")
		}
		return ResolvedRef{Canonical: canonical}, nil
	}, func(resolved ResolvedRef) (*Workflow, error) {
		data, ok := files[resolved.Canonical]
		if !ok {
			return nil, fmt.Errorf("missing_workflow")
		}
		w, err := Parse(data)
		if err != nil {
			return nil, fmt.Errorf("invalid_workflow")
		}
		if err := validateWorkflow(w, validation.schemas, validation.step, validation.protocol, validation.references, nativePlanKeys(w.Jobs)); err != nil {
			if contextfailure.InterruptionOnly(err) {
				return nil, err
			}
			if errors.Is(err, errNativePlanMaterializationLimit) {
				return nil, errNativePlanMaterializationLimit
			}
			return nil, fmt.Errorf("invalid_workflow")
		}
		return w, nil
	}, nativePlanKeys[Job], nil)
	var failure *workflowClosureFailure
	if errors.As(err, &failure) {
		return nil, fmt.Errorf("%s", failure.code)
	}
	return all, err
}

// Inspection permits only fully supplied input expressions. The production
// renderer still defines interpolation, object forwarding and numeric semantics.
func renderNativePlanValue(value any, inputs map[string]any, owner *nativePlanInputMaterialization) (any, error) {
	var check func(any) bool
	var checkErr error
	check = func(value any) bool {
		if err := owner.take(64); err != nil {
			checkErr = err
			return false
		}
		switch value := value.(type) {
		case string:
			if err := owner.take(int64(len(value))); err != nil {
				checkErr = err
				return false
			}
			for _, expression := range skillInputExpression.FindAllString(value, -1) {
				name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expression, "${{"), "}}"))
				name = strings.Split(strings.TrimPrefix(name, "inputs."), ".")[0]
				if _, ok := inputs[name]; !ok {
					return false
				}
			}
			return !strings.Contains(skillInputExpression.ReplaceAllString(value, ""), "${{")
		case map[string]any:
			// Every child must spend at least64 units before rendering. Check
			// that minimum before allocating ordered-key scratch; do not spend
			// the child charges twice or change successful construction weights.
			if int64(len(value)) > owner.remaining/64 {
				owner.remaining = 0
				checkErr = errNativePlanInputMaterializationLimit
				return false
			}
			for key, err := range constructionKeys(value, owner.check) {
				if err != nil {
					checkErr = err
					return false
				}
				if !check(value[key]) {
					return false
				}
			}
		case []any:
			for _, item := range value {
				if !check(item) {
					return false
				}
			}
		}
		return true
	}
	if err := owner.check(); err != nil {
		return nil, err
	}
	if !check(value) {
		if checkErr != nil {
			return nil, checkErr
		}
		return nil, fmt.Errorf("unresolved_occurrence_inputs")
	}
	rendered, err := renderValue(value, expressionContext{Inputs: inputs, nativePlanInputs: owner})
	if err != nil {
		if errors.Is(err, errNativePlanInputMaterializationLimit) || owner.check() != nil {
			return nil, err
		}
		return nil, fmt.Errorf("unresolved_occurrence_inputs")
	}
	// Production substitutes once. Expression-looking text inside a supplied
	// JSON value remains data; it cannot select another context or branch.
	return rendered, nil
}

// Late occurrences can consume only identities already captured from entry
// inputs. Match the production resource filtering and ambiguity checks before
// selecting the forwarded value; a callee cannot introduce a source directory.
func nativePlanForwardedSkill(ctx context.Context, step Step, inputs, entryInputs map[string]any, entrySkills map[string]*SkillSource, projections *nativePlanSkillProjections) (map[string]*SkillSource, error) {
	selection, err := parseSkillSelection(step.With["skill"])
	if err != nil || selection == nil {
		return nil, fmt.Errorf("invalid_skill_selection")
	}
	byIdentity := map[string]*SkillSource{}
	bindings := map[string]*SkillBinding{}
	// Input aliases share one private capture, so hydrate it once for this
	// forwarding comparison while preserving the actual input ambiguity rule.
	bySource := map[*SkillSource]*SkillBinding{}
	unavailable := map[*SkillSource]bool{}
	for _, name := range nativePlanKeys(entrySkills) {
		source := entrySkills[name]
		if unavailable[source] {
			continue
		}
		binding := bySource[source]
		if binding == nil {
			var err error
			binding, err = projections.binding(ctx, source, selection)
			if errors.Is(err, errSkillResourceUnavailable) {
				unavailable[source] = true
				continue
			}
			if err != nil {
				if contextfailure.InterruptionOnly(err) {
					return nil, err
				}
				return nil, fmt.Errorf("invalid_skill_resources")
			}
			bySource[source] = binding
		}
		if err := admitSkillInputBinding(bindings, entryInputs[name], binding); err != nil {
			return nil, fmt.Errorf("ambiguous_skill_input")
		}
		byIdentity[actionHash(binding)] = source
	}
	binding := selectedSkillInputBinding(bindings, inputs[selection.Input])
	source := byIdentity[actionHash(binding)]
	if source == nil {
		return nil, fmt.Errorf("unadmitted_skill_input")
	}
	return map[string]*SkillSource{selection.Input: source}, nil
}

func nativePlanOccurrences(ctx context.Context, all map[string]*Workflow, files map[string][]byte, entry string, entryInputs, suppliedInputs map[string]any, entrySkills map[string]*SkillSource, workspace string, bundle *AssetBundle, materialization *nativePlanMaterialization, envelopes ...bool) (*NativePlan, error) {
	envelope := len(envelopes) > 0 && envelopes[0]
	result := &NativePlan{Sources: bundle, skillProjections: newNativePlanSkillProjections()}
	budget := MaxHelperFiles
	var observedDenial error
	appendTask := func(task NativePlanTask) {
		result.Tasks = append(result.Tasks, task)
		// A pending value is unknown, not a known integrity failure. A string
		// diagnostic produced by this inspection's interruption is not one either.
		if observedDenial == nil && task.Reason != "" && !task.Pending && materialization.interruption == nil {
			observedDenial = fmt.Errorf("%s", task.Reason)
		}
	}
	var calls func(string, string, int, string, map[string]any, map[string]any) error
	calls = func(ref, ancestry string, parent int, jobID string, inputs, supplied map[string]any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		budget--
		if budget < 0 {
			return fmt.Errorf("occurrence_limit")
		}
		// Each actual invocation has resolved defaults and decoded map keys;
		// reject recognized credentials before text scopes or returned evidence.
		if nativePlanCredentialMaterial(inputs) {
			return fmt.Errorf("input_identity_unverified")
		}
		index := len(result.calls)
		result.calls = append(result.calls, nativePlanInvocation{parent: parent, job: jobID, ref: ref, inputs: supplied})
		w := all[ref]
		// Resolved inputs belong to this invocation, never a caller's text cache.
		// The materialization owner and its construction allowance span all calls.
		skillText, err := materialization.skillText.newContext(inputs)
		if err != nil {
			return err
		}
		var walk func([]Step, string, bool, string, string, any) error
		walk = func(steps []Step, prefix string, conditional bool, bindingReason, handler string, parentOutput any) error {
			for i, step := range steps {
				budget--
				if budget < 0 {
					return fmt.Errorf("occurrence_limit")
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				position := fmt.Sprintf("%s/%d", prefix, i+1)
				reason := bindingReason
				if reason == "" {
					if containsExpression(reuseBindings(step)) {
						reason = "unresolved_reuse_bindings"
					} else if validateReuseBindings(step, expressionContext{}) != nil {
						reason = "invalid_reuse_bindings"
					}
				}
				// Entry static bindings retain their existing support; a called
				// workflow cannot introduce another step-definition binding scope.
				if ref != entry && step.Reuse != nil && reason == "" {
					appendTask(NativePlanTask{Coordinate: position, Reason: "unresolved_step_occurrence"})
					continue
				}
				if !envelope && step.If != "" && step.Uses != "agent/run" {
					unsupported := reason
					if unsupported == "" {
						unsupported = "unresolved_step_occurrence"
					}
					appendTask(NativePlanTask{Coordinate: position, Reason: unsupported})
				}
				if step.Conversation != nil {
					appendTask(NativePlanTask{Coordinate: position, Reason: "unresolved_conversation"})
				}
				if handler != "" {
					if reason == "" && step.Uses == "agent/run" && step.With["input"] == nil {
						reason = "unresolved_lifecycle_controls"
					}
					step = nativePlanLifecycleStep(step, parentOutput, handler)
				}
				if envelope && step.Uses != "agent/run" && len(step.Sequence) == 0 && len(step.Parallel) == 0 && len(step.Conversation) == 0 {
					kind := "orchestration"
					switch {
					case step.Protocol == ContainerActionV1:
						kind = "container-action"
					case isDockerStep(step):
						kind = "container"
					case step.Run != "" || len(step.Argv) > 0:
						kind = "command"
					case isApplicationAction(step.Uses):
						kind = "registered-action"
					case step.Uses == "input/wait":
						kind = "external-input"
					}
					result.Boundaries = append(result.Boundaries, NativePlanBoundary{Coordinate: position, Kind: kind, Identity: actionHash(step), Status: "pending_execution_admission"})
				}
				if step.Uses == "agent/run" {
					task := NativePlanTask{Reason: reason}
					if reason == "" {
						task = nativePlanTask(w, files, ref, step, inputs, materialization)
					}
					if task.Reason == "" && step.With["skill"] != nil {
						skills := entrySkills
						var err error
						if ref != entry || len(task.CatalogMembers) != 0 {
							skills, err = nativePlanForwardedSkill(ctx, step, inputs, entryInputs, entrySkills, result.skillProjections)
						}
						if err == nil {
							task.SkillDefaultModel = task.Definition.Model == "" && step.With["model"] == nil
							task.Skill, err = nativePlanSkill(ctx, w, step, task, skills, inputs, workspace, result.skillProjections, skillText)
						}
						if err != nil {
							if contextfailure.InterruptionOnly(err) {
								return err
							}
							task.Reason = err.Error()
						} else {
							task.SkillBinding = nativePlanSkillBindingID(task.Skill.Binding)
						}
					}
					task.Coordinate = position
					if reason == "" && (conditional || step.If != "") {
						if task.Reason == "" {
							task.Reason, task.Pending = "unresolved_condition", true
						}
					}
					appendTask(task)
				}
				for j, children := range [][]Step{step.Parallel, step.Sequence, step.OnResult, step.OnComplete, step.OnIncomplete, step.OnError, step.OnFailure, step.Finally} {
					kind := []string{"", "", "onResult", "onComplete", "onIncomplete", "onError", "onFailure", "finally"}[j]
					if err := walk(children, fmt.Sprintf("%s/children/%d", position, j+1), conditional || step.If != "", reason, kind, step.With["output"]); err != nil {
						return err
					}
				}
			}
			return nil
		}
		for _, id := range nativePlanKeys(w.Jobs) {
			budget--
			if budget < 0 {
				return fmt.Errorf("occurrence_limit")
			}
			job := w.Jobs[id]
			coordinate := ancestry + "/jobs/" + id
			if !envelope && (job.If != "" || job.ForEach != nil || job.Repeat != nil || job.Container != nil) {
				appendTask(NativePlanTask{Coordinate: coordinate, Reason: "unresolved_job_occurrence"})
				continue
			}
			if envelope && job.Container != nil {
				result.Boundaries = append(result.Boundaries, NativePlanBoundary{Coordinate: coordinate, Kind: "shared-container", Identity: actionHash(job.Container), Status: "pending_execution_admission"})
			}
			if envelope && job.Secrets != nil {
				result.Boundaries = append(result.Boundaries, NativePlanBoundary{Coordinate: coordinate, Kind: "secret-reference-mapping", Identity: actionHash(job.Secrets), Status: "pending_execution_admission"})
			}
			if job.Uses != "" {
				// The actual renderMap producer treats omitted arguments as an empty
				// map. Keep that valid call shape within the same bounded renderer.
				with := job.With
				if with == nil {
					with = map[string]any{}
				}
				value, err := renderNativePlanValue(with, inputs, materialization.inputValues)
				args, ok := value.(map[string]any)
				ref, _ := CanonicalLocalRef(job.Uses)
				supplied := args
				if err == nil && ok && (job.Secrets == nil || envelope) {
					args, err = materialization.inputValues.resolveInputs(all[ref].On.WorkflowCall, args)
				} else if err == nil {
					err = fmt.Errorf("unresolved_occurrence_inputs")
				}
				if err != nil {
					if contextfailure.InterruptionOnly(err) {
						return err
					}
					reason := "unresolved_occurrence_inputs"
					if errors.Is(err, errNativePlanInputMaterializationLimit) {
						reason = errNativePlanInputMaterializationLimit.Error()
					}
					appendTask(NativePlanTask{Coordinate: coordinate, Reason: reason, Pending: envelope && reason == "unresolved_occurrence_inputs"})
					continue
				}
				start := len(result.Tasks)
				if err := calls(ref, coordinate+"/calls/"+ref, index, id, args, supplied); err != nil {
					return err
				}
				if envelope && (job.If != "" || job.ForEach != nil || job.Repeat != nil) {
					for i := start; i < len(result.Tasks); i++ {
						if result.Tasks[i].Reason == "" {
							result.Tasks[i].Reason = "unresolved_job_occurrence"
							result.Tasks[i].Pending = true
						}
					}
				}
			} else if err := walk(job.Steps, coordinate+"/steps", envelope && (job.If != "" || job.ForEach != nil || job.Repeat != nil), "", "", nil); err != nil {
				return err
			}
		}
		return nil
	}
	if err := calls(entry, entry, -1, "", entryInputs, suppliedInputs); err != nil {
		return nil, errors.Join(observedDenial, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(observedDenial, err)
	}
	return result, nil
}
