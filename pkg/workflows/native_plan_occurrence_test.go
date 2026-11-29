package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

func TestNativePlanOccurrenceInputRenderingAgreesWithProduction(t *testing.T) {
	inputs := map[string]any{"object": map[string]any{"integer": json.Number("9007199254740993"), "enabled": true}, "name": "review", "number": json.Number("1.25")}
	values := map[string]any{"object": "${{ inputs.object }}", "field": "${{ inputs.object.integer }}", "text": "Inspect ${{ inputs.name }}", "number": "${{ inputs.number }}", "list": []any{"${{ inputs.name }}", false}}
	expected, err := renderMap(values, expressionContext{Inputs: inputs})
	if err != nil {
		t.Fatal(err)
	}
	actual, err := renderNativePlanValue(values, inputs, newNativePlanInputMaterialization(t.Context()))
	if err != nil || !reflect.DeepEqual(expected, actual) {
		t.Fatal("restricted input boundary changed production rendering", expected, actual, err)
	}
	for _, invalid := range []any{"${{ inputs.absent }}", "${{ secrets.TOKEN }}", "${{ needs.previous.outputs.name }}", "${{ item.name }}", "${{ inputs.name == 'review' }}"} {
		if _, err := renderNativePlanValue(invalid, inputs, newNativePlanInputMaterialization(t.Context())); err == nil {
			t.Fatal("unresolved or state expression admitted", invalid)
		}
	}
}

func TestNativePlanClosureAndOccurrenceBounds(t *testing.T) {
	const entry = "workflows/main.yml"
	for _, variant := range []string{"cycle", "depth", "closure", "occurrences", "canceled"} {
		t.Run(variant, func(t *testing.T) {
			files := map[string][]byte{entry: []byte("jobs: {work: {steps: [{run: echo bounded, shell: sh}]}}\n")}
			switch variant {
			case "cycle":
				files[entry] = []byte("on: {workflow_call: {}}\njobs: {again: {uses: workflows/main.yml}}\n")
			case "depth":
				for i := 0; i <= maxReusableWorkflowDepth+1; i++ {
					name := fmt.Sprintf("workflows/call%d.yml", i)
					files[name] = []byte(fmt.Sprintf("on: {workflow_call: {}}\njobs: {next: {uses: workflows/call%d.yml}}\n", i+1))
				}
				files[entry] = []byte("jobs: {next: {uses: workflows/call0.yml}}\n")
			case "closure":
				var jobs strings.Builder
				jobs.WriteString("jobs:\n")
				for i := 0; i <= maxWorkflowDefinitions; i++ {
					name := fmt.Sprintf("workflows/call%d.yml", i)
					fmt.Fprintf(&jobs, "  job%d: {uses: %s}\n", i, name)
					files[name] = []byte("on: {workflow_call: {}}\njobs: {work: {steps: [{run: echo bounded, shell: sh}]}}\n")
				}
				files[entry] = []byte(jobs.String())
			case "occurrences":
				for i := 0; i < 13; i++ {
					name := fmt.Sprintf("workflows/call%d.yml", i)
					files[name] = []byte(fmt.Sprintf("on: {workflow_call: {}}\njobs: {first: {uses: workflows/call%d.yml}, second: {uses: workflows/call%d.yml}}\n", i+1, i+1))
				}
				files["workflows/call13.yml"] = []byte("on: {workflow_call: {}}\njobs: {work: {steps: [{run: echo bounded, shell: sh}]}}\n")
				files[entry] = []byte("jobs: {next: {uses: workflows/call0.yml}}\n")
			}
			var sources []NativePlanSource
			for name, data := range files {
				sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: name, Mode: 0644, Data: data}})
			}
			ctx := t.Context()
			if variant == "canceled" {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			plan, err := InspectNativePlan(ctx, sources, entry)
			if err == nil || plan != nil {
				t.Fatal("invalid or unbounded closure produced public evidence", variant, plan, err)
			}
			if variant == "occurrences" && err.Error() != "occurrence_limit" {
				t.Fatal("fanout failed before exercising occurrence bound", err)
			}
			if variant == "closure" && err.Error() != "workflow_closure_limit" {
				t.Fatal("closure failed before exercising definition bound", err)
			}
			if variant == "depth" && err.Error() != "workflow_depth_limit" {
				t.Fatal("chain failed before exercising depth bound", err)
			}
		})
	}
}

func TestNativePlanForwardedSkillFiltersUnavailableResourcesAndAmbiguity(t *testing.T) {
	makeSource := func(name, resource string) *SkillSource {
		t.Helper()
		entry := "skills/" + name + "/SKILL.md"
		source, err := NewSkillSource(name, entry, strings.Repeat("a", 64), []AssetInput{{Path: entry, Mode: 0644, Data: []byte("---\nname: " + name + "\ndescription: Inspect\n---\nInstructions\n")}, {Path: "skills/" + name + "/" + resource, Mode: 0644, Data: []byte("Resource")}})
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	selection := map[string]any{"input": "forwarded", "resources": []any{"selected.txt"}, "evidence": map[string]any{"invocation": "required"}}
	step := Step{With: map[string]any{"skill": selection}}
	entryInputs := map[string]any{"first": map[string]any{"directory": "/first"}, "second": map[string]any{"directory": "/second"}}
	sources := map[string]*SkillSource{"first": makeSource("first", "selected.txt"), "second": makeSource("second", "other.txt")}
	forwarded := map[string]any{"forwarded": entryInputs["first"]}
	projections := newNativePlanSkillProjections()
	actual, err := nativePlanForwardedSkill(t.Context(), step, forwarded, entryInputs, sources, projections)
	if err != nil || actual["forwarded"] != sources["first"] {
		t.Fatal("unused unavailable resource poisoned exact selected source", actual, err)
	}
	forwarded["forwarded"] = entryInputs["second"]
	if _, err := nativePlanForwardedSkill(t.Context(), step, forwarded, entryInputs, sources, projections); err == nil {
		t.Fatal("source without selected resource admitted")
	}
	sources["second"] = makeSource("second", "selected.txt")
	entryInputs["second"] = entryInputs["first"]
	forwarded["forwarded"] = entryInputs["first"]
	if _, err := nativePlanForwardedSkill(t.Context(), step, forwarded, entryInputs, sources, projections); err == nil || err.Error() != "ambiguous_skill_input" {
		t.Fatal("different captured bindings shared an entry identity", err)
	}
}

func TestNativePlanCalleeScopeAndAggregateAllowances(t *testing.T) {
	for _, control := range []string{"validation-scope", "named-weight-scope", "validation-budget", "key-budget", "canceled"} {
		t.Run(control, func(t *testing.T) {
			first := &Workflow{Schemas: map[string]map[string]any{"Review": {"type": "string", "pattern": "^a+$"}}}
			second := &Workflow{Schemas: map[string]map[string]any{"Review": {"type": "string", "pattern": "^b+$"}}}
			step := Step{Uses: "agent/run", With: map[string]any{"output": map[string]any{"format": "json", "schema": "Review", "repair-attempts": 0}}}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			validation := newNativePlanValidation(ctx)
			cost, reason := validation.materialization.outputWeight(first, step.With["output"])
			if reason != "" || cost <= 0 {
				t.Fatal("invalid small allowance fixture", cost, reason)
			}
			if control == "validation-budget" {
				validation.remaining = cost
			}
			if control == "key-budget" {
				key, err := nativePlanOutputValidationKey(step)
				if err != nil {
					t.Fatal(err)
				}
				validation.keyRemaining = int64(len(key))
			}
			if err := validation.step(first, step); err != nil || !validation.allowed(first, step) {
				t.Fatal("first callee was not validated", err)
			}
			switch control {
			case "validation-scope":
				second.Schemas["Review"]["type"] = "invalid"
				// Named type constraints belong to the actual declaration pass.
				if err := validation.schemas(second); err == nil {
					t.Fatal("invalid callee named schema passed declaration validation")
				}
				// Step parsing retains legacy inline type semantics. A malformed
				// pattern reaches its real shared compiler and proves cache scope.
				second.Schemas["Review"]["type"] = "string"
				second.Schemas["Review"]["pattern"] = "["
				if err := validation.step(second, step); err == nil || validation.allowed(second, step) {
					t.Fatal("callee borrowed validation of another Review schema", err)
				}
			case "named-weight-scope":
				second.Schemas["Review"]["pattern"] = "(?:" + strings.Repeat("a", 256) + "){1000}"
				if _, reason := validation.materialization.outputWeight(second, step.With["output"]); reason != "output_materialization_limit" {
					t.Fatal("callee borrowed another named schema's small weight", reason)
				}
			case "validation-budget", "key-budget":
				if err := validation.step(second, step); err != nil || validation.allowed(second, step) {
					t.Fatal("new callee reset the aggregate allowance", err)
				}
				if err := validation.step(second, Step{}); err != nil || !validation.allowed(second, Step{}) {
					t.Fatal("independent no-output control was rejected", err)
				}
			case "canceled":
				if err := validation.step(second, step); err != nil {
					t.Fatal(err)
				}
				cancel()
				if err := validation.step(second, step); err != context.Canceled {
					t.Fatal("cached callee ignored cancellation", err)
				}
			}
		})
	}
}

func TestNativePlanCallsShareRetainedOutputAllowance(t *testing.T) {
	entry := "workflows/main.yml"
	files := map[string][]byte{
		entry:                     []byte("jobs: {a: {uses: workflows/a.yml}, b: {uses: workflows/b.yml}}"),
		"workflows/a.yml":         []byte("on: {workflow_call: {}}\njobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, output: {format: json, schema: Review, repair-attempts: 0}}}]}}\nschemas: {Review: {type: string}}"),
		"workflows/b.yml":         []byte("on: {workflow_call: {}}\njobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, output: {format: json, schema: Review, repair-attempts: 0}}}]}}\nschemas: {Review: {type: boolean}}"),
		"workflows/reviewer.yaml": []byte("name: reviewer\ndescription: Review\ninstructions: Review\n"),
	}
	validation := newNativePlanValidation(t.Context())
	all, err := nativePlanClosure(t.Context(), files, entry, validation)
	if err != nil {
		t.Fatal(err)
	}
	materialization := newNativePlanMaterialization(t.Context())
	materialization.validation = validation
	cost, reason := materialization.outputWeight(all["workflows/a.yml"], all["workflows/a.yml"].Jobs["work"].Steps[0].With["output"])
	if reason != "" || cost <= 0 {
		t.Fatal("invalid small retained allowance", cost, reason)
	}
	materialization.outputRemaining = cost
	plan, err := nativePlanOccurrences(t.Context(), all, files, entry, nil, nil, nil, "/workspace", nil, materialization)
	if err != nil || len(plan.Tasks) != 2 || plan.Tasks[0].Reason != "" || plan.Tasks[0].Output == nil || plan.Tasks[1].Reason != "output_materialization_limit" || plan.Tasks[1].Definition != nil || plan.Tasks[1].Output != nil || materialization.outputRemaining != 0 {
		t.Fatal("callee reset retained output allowance", plan, err)
	}
}

func TestNativePlanCalledCatalogOwnsDefinitionAndOutput(t *testing.T) {
	step := "{uses: agent/run, with: {agent: {select: '${{ inputs.choice }}', definitions: {review: reviewer, same: reviewer/agent.yaml}}, prompt: Review, output: {format: json, schema: Review, repair-attempts: 0}}}"
	workflow := "jobs: {a: {uses: workflows/child.yml, with: {choice: review}}, b: {uses: workflows/child.yml, with: {choice: same}}}"
	definition := "name: reviewer\ndescription: Review\ninstructions: " + strings.Repeat("x", 32<<10) + "\nmodel: original\n"
	sources := nativePlanCapturedSources(workflow, definition)
	sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {choice: {type: string}}}}\nschemas: {Review: {type: object, properties: {label: {type: string, pattern: '^a+$'}}}}\njobs: {work: {steps: [" + step + "]}}")}})
	plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml")
	if err != nil || len(plan.Tasks) != 2 {
		t.Fatal("called catalog occurrences disappeared", plan, err)
	}
	first, second := plan.Tasks[0], plan.Tasks[1]
	if first.Reason != "" || second.Reason != "" || first.CatalogSelection != "review" || second.CatalogSelection != "same" || len(first.CatalogMembers) != 2 || len(second.CatalogMembers) != 2 || first.Definition == second.Definition || first.Output == second.Output || unsafe.StringData(first.Definition.Bytes) != unsafe.StringData(second.Definition.Bytes) || first.Coordinate == second.Coordinate {
		t.Fatal("called catalogs lost cached raw storage or independent controls", plan)
	}
	first.Definition.Model = "changed"
	first.CatalogMembers[1].NativePolicy = &NativeTaskPolicy{NativeTools: []string{"changed"}}
	first.Output.Schema["properties"].(map[string]any)["label"].(map[string]any)["pattern"] = "changed"
	if second.Definition.Model != "original" || second.CatalogMembers[1].NativePolicy != nil || second.Output.Schema["properties"].(map[string]any)["label"].(map[string]any)["pattern"] != "^a+$" {
		t.Fatal("called catalog mutation reached sibling", second)
	}
}

func TestNativePlanReusableOutputPreflight(t *testing.T) {
	for _, control := range []string{"inline", "handler", "completion", "protocol", "named"} {
		t.Run(control, func(t *testing.T) {
			pattern := "(?:" + strings.Repeat("a", 256) + "){1000}"
			schema := map[string]any{"type": "string", "pattern": pattern}
			output := map[string]any{"format": "json", "schema": schema}
			step := map[string]any{"uses": "agent/run", "with": map[string]any{"agent": "reviewer", "prompt": "Review", "output": output}}
			child := map[string]any{"on": map[string]any{"workflow_call": map[string]any{}}}
			switch control {
			case "handler":
				step["with"].(map[string]any)["input"] = map[string]any{"literal": true}
				step = map[string]any{"uses": "agent/run", "with": map[string]any{"agent": "reviewer", "prompt": "Parent"}, "onError": []any{step}}
			case "completion":
				step["onComplete"] = []any{map[string]any{"argv": []any{"true"}}}
			case "protocol":
				step = map[string]any{"uses": "docker://alpine", "protocol": "action-v1", "effect": "read_only", "input-schema": map[string]any{"type": "object"}, "output-schema": schema}
			case "named":
				child["schemas"] = map[string]any{"Review": schema}
				output["schema"] = "Review"
			}
			child["jobs"] = map[string]any{"work": map[string]any{"steps": []any{step}}}
			raw, err := json.Marshal(child)
			if err != nil {
				t.Fatal(err)
			}
			sources := nativePlanCapturedSources("jobs: {call: {uses: workflows/child.yml}}", "name: reviewer\ndescription: Review\ninstructions: Review\n")
			sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: raw}})
			plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml")
			if control == "named" || control == "protocol" {
				if plan != nil || err == nil || err.Error() != "output_materialization_limit" {
					t.Fatal("callee parser ran before its output allowance", plan, err)
				}
				return
			}
			if err != nil || plan == nil || len(plan.Tasks) == 0 {
				t.Fatal("bounded callee occurrence disappeared", plan, err)
			}
			task := plan.Tasks[len(plan.Tasks)-1]
			if task.Reason != "output_materialization_limit" || task.Definition != nil || task.Output != nil || !strings.Contains(task.Coordinate, "/calls/workflows/child.yml/") {
				t.Fatal("called output escaped preflight", task)
			}
		})
	}
}

func TestNativePlanCalledAncestorReasonsSurviveLifecycle(t *testing.T) {
	for _, control := range []string{"static-called", "dynamic-called"} {
		t.Run(control, func(t *testing.T) {
			binding := "Literal"
			if control == "dynamic-called" {
				binding = "${{ inputs.value }}"
			}
			child := "on: {workflow_call: {inputs: {value: {type: string, default: Literal}, flag: {type: boolean, default: true}}}}\nstep-definitions: {outer: {parameters: {unused: {type: string, required: true}}, step: {sequence: [{uses: agent/run, with: {agent: reviewer, prompt: Parent}, onError: [{uses: agent/run, if: '${{ inputs.flag }}', with: {agent: reviewer, prompt: Handler}}]}]}}}\njobs: {work: {steps: [{id: use, use-definition: outer, with: {unused: '" + binding + "'}}]}}"
			sources := nativePlanCapturedSources("jobs: {call: {uses: workflows/child.yml}}", "name: reviewer\ndescription: Review\ninstructions: Review\n")
			sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte(child)}})
			plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml")
			if err != nil || plan == nil || len(plan.Tasks) == 0 {
				t.Fatal("called reuse boundary disappeared", plan, err)
			}
			want, count := "unresolved_step_occurrence", 1
			if control == "dynamic-called" {
				want, count = "unresolved_reuse_bindings", 2
			}
			if len(plan.Tasks) != count {
				t.Fatal("called reuse lost physical occurrence controls", plan)
			}
			for _, task := range plan.Tasks {
				if task.Reason != want || task.Definition != nil || task.Output != nil || task.Skill != nil {
					t.Fatal("handler or condition erased ancestor binding reason", task)
				}
			}
		})
	}
}

func TestNativePlanCalledSkillsShareTextOwnerWithFreshInputScopes(t *testing.T) {
	for _, variant := range []string{"contexts", "request-budget"} {
		t.Run(variant, func(t *testing.T) {
			const entry = "workflows/main.yml"
			step := "{uses: agent/run, with: {agent: {select: review, definitions: {review: reviewer.yaml}}, prompt: Review, skill: {input: selected, arguments: 'x${{ inputs.subject }}', resources: [note.txt], evidence: {invocation: required}}}}"
			inputs := map[string]any{"selected": map[string]any{"directory": "/declared/review"}, "subject": strings.Repeat("R", 512)}
			files := map[string][]byte{
				entry:                     []byte("on: {workflow_call: {inputs: {selected: {type: skill, required: true}, subject: {type: string, required: true}}}}\njobs: {a_entry: {steps: [" + step + "]}, b_first: {uses: workflows/child.yml, with: {selected: '${{ inputs.selected }}', subject: '" + strings.Repeat("L", 512) + "'}}, c_second: {uses: workflows/child.yml, with: {selected: '${{ inputs.selected }}', subject: '" + strings.Repeat("B", 512) + "'}}}"),
				"workflows/child.yml":     []byte("on: {workflow_call: {inputs: {selected: {type: skill, required: true}, subject: {type: string, required: true}}}}\njobs: {work: {steps: [" + step + "," + step + "]}}"),
				"workflows/reviewer.yaml": []byte("name: reviewer\ndescription: Review\ninstructions: Review\n"),
			}
			validation := newNativePlanValidation(t.Context())
			all, err := nativePlanClosure(t.Context(), files, entry, validation)
			if err != nil {
				t.Fatal("invalid called text fixture", err)
			}
			resolved, err := resolveInputs(all[entry].On.WorkflowCall, inputs, nil)
			if err != nil {
				t.Fatal(err)
			}
			source, err := NewSkillSource("review", "skills/review/SKILL.md", strings.Repeat("a", 64), []AssetInput{{Path: "skills/review/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}, {Path: "skills/review/note.txt", Mode: 0644, Data: []byte("note")}})
			if err != nil {
				t.Fatal(err)
			}
			materialization := newNativePlanMaterialization(t.Context())
			materialization.validation = validation
			// Two complete 512-byte contexts fit; the third must share their remaining
			// request allowance. No large allocation or production-only test knob needed.
			if variant == "request-budget" {
				materialization.skillText.remaining = 2000
			}
			plan, err := nativePlanOccurrences(t.Context(), all, files, entry, resolved, inputs, map[string]*SkillSource{"selected": source}, "/workspace", nil, materialization)
			if err != nil || plan == nil || len(plan.Tasks) != 5 {
				t.Fatal("called selected occurrences disappeared", plan, err)
			}
			for i, task := range plan.Tasks {
				if variant == "request-budget" && i >= 3 {
					if task.Reason != "skill_text_materialization_limit" || task.Skill != nil || task.SkillBinding != "" {
						t.Fatal("callee reset shared text budget or retained false binding", i, task)
					}
					continue
				}
				subject := strings.Repeat("R", 512)
				if i >= 1 {
					subject = strings.Repeat("L", 512)
				}
				if i >= 3 {
					subject = strings.Repeat("B", 512)
				}
				if task.Reason != "" || task.Skill == nil || task.Skill.Arguments != "x"+subject || task.CatalogSelection != "review" {
					t.Fatal("callee borrowed root or sibling input scope", i, task)
				}
			}
			if plan.Tasks[1].Skill == plan.Tasks[2].Skill || unsafe.StringData(plan.Tasks[1].Skill.Arguments) != unsafe.StringData(plan.Tasks[2].Skill.Arguments) {
				t.Fatal("callee repeated text not shared or mutable invocation shared")
			}
			plan.Tasks[1].Skill.Resources[0] = "changed"
			if plan.Tasks[2].Skill.Resources[0] != "note.txt" {
				t.Fatal("called mutable controls aliased")
			}
			if variant == "request-budget" && materialization.skillText.remaining >= 2000 {
				t.Fatal("request text allowance was replaced or unused")
			}
		})
	}
}

func TestNativePlanCalledResolvedDefaultsRejectCredentialMaterial(t *testing.T) {
	for _, variant := range []string{"callee-value", "callee-key", "nested-default", "override-positive", "ordinary-positive"} {
		t.Run(variant, func(t *testing.T) {
			inputType := "string"
			value := `"Bearer\tabcdefghijklmnop"`
			with := ""
			switch variant {
			case "callee-key":
				inputType = "object"
				value = `{"Bearer\tabcdefghijklmnop": ordinary}`
			case "nested-default":
				inputType = "object"
				value = `{nested: ["Bearer\u0020abcdefghijklmnop"]}`
			case "override-positive":
				with = ", with: {subject: ordinary}"
			case "ordinary-positive":
				value = "ordinary"
			}
			sources := []NativePlanSource{
				{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte("jobs: {call: {uses: workflows/child.yml" + with + "}}")}},
				{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {subject: {type: " + inputType + ", default: " + value + "}}}}\njobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}]}}")}},
				{Classification: "nonsecret", Input: AssetInput{Path: "workflows/reviewer.yaml", Mode: 0644, Data: []byte("name: reviewer\ndescription: Review\ninstructions: Review\n")}},
			}
			plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml")
			if variant == "ordinary-positive" || variant == "override-positive" {
				if err != nil || plan == nil || len(plan.Tasks) != 1 || plan.Tasks[0].Reason != "" || plan.Tasks[0].Definition == nil {
					t.Fatal("valid effective callee defaults rejected", plan, err)
				}
			} else if err == nil || err.Error() != "input_identity_unverified" || plan != nil {
				t.Fatal("decoded callee defaults produced evidence", plan, err)
			}
		})
	}
}
