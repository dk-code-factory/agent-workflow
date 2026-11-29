package workflows

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unsafe"
)

func TestNativePlanSkillTextSharesRepeatedExpansion(t *testing.T) {
	step := "{uses: agent/run, with: {agent: reviewer, prompt: Review, model: fixed-model, workspace: nested, skill: {input: selected, arguments: 'x${{ inputs.subject }}', resources: [note.txt], children: [{name: reader, prompt: 'Read ${{ inputs.subject }}', description: 'Review ${{ inputs.label }}', tools: [Read], resources: [note.txt], model: inherit, max-turns: 2, max-calls: 1, background: false}], evidence: {invocation: required, children: [reader]}}}}"
	steps := make([]string, 12)
	for i := range steps {
		steps[i] = step
	}
	workflow := "on: {workflow_call: {inputs: {selected: {type: skill}, subject: {type: string}, label: {type: string}}}}\njobs: {review: {steps: [" + strings.Join(steps, ",") + "]}}"
	sources := nativePlanCapturedSources(workflow, "name: reviewer\ndescription: Review\ninstructions: Review\n")
	sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}}, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/note.txt", Mode: 0644, Data: []byte("note")}})
	selection := NativePlanSelection{Classification: "nonsecret", Workspace: "/workspace", Inputs: map[string]any{"selected": map[string]any{"directory": "/declared/review"}, "subject": strings.Repeat("p", 1024), "label": "proposal"}, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
	plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml", selection)
	if err != nil || plan == nil || len(plan.Tasks) != len(steps) {
		t.Fatal("repeated valid selections disappeared", plan, err)
	}
	first := plan.Tasks[0].Skill
	if first == nil || len(first.Arguments) != 1025 || len(first.Children) != 1 {
		t.Fatal("fixture lost selected controls", plan.Tasks[0])
	}
	for _, task := range plan.Tasks {
		skill := task.Skill
		if task.Reason != "" || skill == nil || len(skill.Children) != 1 {
			t.Fatal("valid repeated selection was rejected", task)
		}
		for _, pair := range [][2]string{{first.Arguments, skill.Arguments}, {first.Model, skill.Model}, {first.Workspace, skill.Workspace}, {first.Children[0].Prompt, skill.Children[0].Prompt}, {first.Children[0].Description, skill.Children[0].Description}} {
			if pair[0] != pair[1] || unsafe.StringData(pair[0]) != unsafe.StringData(pair[1]) {
				t.Fatal("repeated text was rematerialized")
			}
		}
	}
	second := plan.Tasks[1].Skill
	if first == second || &first.Children[0] == &second.Children[0] {
		t.Fatal("mutable invocation controls were shared")
	}
	first.Resources[0], first.Children[0].Resources[0], first.Children[0].Tools[0] = "changed", "changed", "changed"
	first.Arguments, first.Children[0].Prompt, first.Binding.Assets.ID = "changed", "changed", "changed"
	if second.Resources[0] != "note.txt" || second.Children[0].Resources[0] != "note.txt" || second.Children[0].Tools[0] != "Read" || len(second.Arguments) != 1025 || !strings.HasPrefix(second.Children[0].Prompt, "Read ") || second.Binding.Assets.ID == "changed" {
		t.Fatal("control mutation crossed occurrences", second)
	}
}

func TestNativePlanSkillTextSeparatesInputContexts(t *testing.T) {
	owner := newNativePlanSkillText(t.Context())
	first, err := owner.newContext(map[string]any{"subject": "one", "prefix": "x"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := owner.newContext(map[string]any{"subject": "two"})
	if err != nil {
		t.Fatal(err)
	}
	value := "x${{ inputs.subject }}"
	one, err := admitSkillText(value, expressionContext{Inputs: map[string]any{"subject": "wrong"}, skillText: first})
	if err != nil || one != "xone" {
		t.Fatal("scope did not use its captured owned inputs", one, err)
	}
	two, err := admitSkillText(value, expressionContext{skillText: second})
	if err != nil || two != "xtwo" {
		t.Fatal("callee context borrowed caller expansion", two, err)
	}
	equal, err := admitSkillText("${{ inputs.prefix }}one", expressionContext{skillText: first})
	if err != nil || equal != one || unsafe.StringData(equal) != unsafe.StringData(one) {
		t.Fatal("equal completed text was not interned", equal, err)
	}
	remaining := owner.remaining
	if _, err := admitSkillText(value, expressionContext{skillText: first}); err != nil || owner.remaining != remaining {
		t.Fatal("repeated hit consumed another allowance", err)
	}
	for _, literal := range []bool{false, true} {
		before := owner.remaining
		text, err := admitSkillText("ordinary", expressionContext{skillText: first, Literal: literal})
		if err != nil || text != "ordinary" || owner.remaining >= before {
			t.Fatal("literal mode aliased a different context key", literal, text, err)
		}
	}
}

func TestNativePlanSkillTextReservesBeforeConstruction(t *testing.T) {
	for _, variant := range []string{"boundary", "one-byte-over", "context-overhead"} {
		t.Run(variant, func(t *testing.T) {
			owner := newNativePlanSkillText(t.Context())
			owner.remaining = 64 + int64(len("authored")) + int64(len("payload")) + 128
			if variant == "one-byte-over" {
				owner.remaining--
			}
			if variant == "context-overhead" {
				owner.remaining = 63
			}
			scope, err := owner.newContext(nil)
			if variant == "context-overhead" {
				if scope != nil || !errors.Is(err, errNativePlanSkillTextLimit) || owner.remaining != 63 {
					t.Fatal("context allocated before reservation", scope, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			build := func() (string, error) { calls++; return strings.Clone("payload"), nil }
			key := nativePlanSkillTextKey{kind: "render", text: "authored"}
			text, err := scope.construct(key, int64(len("payload")), build)
			if variant == "one-byte-over" {
				if !errors.Is(err, errNativePlanSkillTextLimit) || calls != 0 || len(scope.cache) != 0 || len(owner.texts) != 0 {
					t.Fatal("over-budget text reached construction", text, calls, err)
				}
				return
			}
			if err != nil || text != "payload" || owner.remaining != 0 || calls != 1 {
				t.Fatal("exact budget boundary changed", text, owner.remaining, calls, err)
			}
			hit, err := scope.construct(key, int64(len("payload")), build)
			if err != nil || calls != 1 || unsafe.StringData(hit) != unsafe.StringData(text) {
				t.Fatal("exhausted budget rejected or rebuilt a valid hit", hit, calls, err)
			}
			_, err = scope.construct(nativePlanSkillTextKey{kind: "render", text: "other"}, 1, build)
			if !errors.Is(err, errNativePlanSkillTextLimit) || calls != 1 {
				t.Fatal("new construction bypassed exhausted budget", calls, err)
			}
		})
	}
}

func TestNativePlanSkillTextCancellation(t *testing.T) {
	for _, variant := range []string{"hit", "miss", "workspace-hit", "workspace-miss", "new-context", "during-construction"} {
		t.Run(variant, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner := newNativePlanSkillText(ctx)
			scope, err := owner.newContext(map[string]any{"subject": "proposal"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := admitSkillText("x${{ inputs.subject }}", expressionContext{skillText: scope}); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(variant, "workspace-") {
				if _, err := scope.workspace("/workspace", "nested"); err != nil {
					t.Fatal(err)
				}
			}
			before, entries := owner.remaining, len(scope.cache)
			if variant == "during-construction" {
				_, err = scope.construct(nativePlanSkillTextKey{text: "during"}, 1, func() (string, error) { cancel(); return "x", nil })
				if !errors.Is(err, context.Canceled) || len(scope.cache) != 1 {
					t.Fatal("canceled construction entered the cache", err)
				}
				return
			}
			cancel()
			if variant == "new-context" {
				_, err = owner.newContext(nil)
			} else if strings.HasPrefix(variant, "workspace-") {
				value := "nested"
				if variant == "workspace-miss" {
					value = "other"
				}
				_, err = scope.workspace("/workspace", value)
			} else {
				value := "x${{ inputs.subject }}"
				if variant == "miss" {
					value = "y${{ inputs.subject }}"
				}
				_, err = admitSkillText(value, expressionContext{skillText: scope})
			}
			if !errors.Is(err, context.Canceled) || owner.remaining != before || len(scope.cache) != entries {
				t.Fatal("cancellation changed cache/accounting", err)
			}
		})
	}
}

func TestNativePlanSkillTextBoundsEverySink(t *testing.T) {
	for _, sink := range []string{"arguments", "model", "workspace", "child-prompt", "child-description"} {
		t.Run(sink, func(t *testing.T) {
			owner := newNativePlanSkillText(t.Context())
			scope, err := owner.newContext(map[string]any{"subject": "proposal"})
			if err != nil {
				t.Fatal(err)
			}
			ec := expressionContext{skillText: scope}
			for _, text := range []string{"steady", "Read", "Review"} {
				if _, err := admitSkillText(text, ec); err != nil {
					t.Fatal(err)
				}
			}
			if sink != "workspace" {
				if _, err := scope.workspace("/workspace", "nested"); err != nil {
					t.Fatal(err)
				}
			}
			step := Step{Definition: &AgentDefinition{Model: "fixture"}, With: map[string]any{}}
			selection := &SkillSelection{Arguments: "steady", Resources: []string{"note.txt"}}
			target := "x${{ inputs.subject }}"
			switch sink {
			case "arguments":
				selection.Arguments = target
			case "model":
				step.With["model"] = target
			case "child-prompt", "child-description":
				foreground := false
				selection.Children = []SkillChildSelection{{Name: "reader", Prompt: "Read", Description: "Review", Model: "inherit", Tools: []string{"Read"}, Resources: []string{"note.txt"}, MaxTurns: 2, MaxCalls: 1, Background: &foreground}}
				selection.Evidence.Children = []string{"reader"}
				if sink == "child-prompt" {
					selection.Children[0].Prompt = target
				} else {
					selection.Children[0].Description = target
				}
			}
			owner.remaining = 0
			plan, err := buildSkillInvocationWithContract(step, &SkillBinding{}, selection, ec, func() (string, error) { return scope.workspace("/workspace", "nested") }, func() (*AgentOutputContract, error) { return nil, nil })
			if plan != nil || !errors.Is(err, errNativePlanSkillTextLimit) {
				t.Fatal("sink bypassed aggregate text reservation", sink, plan, err)
			}
		})
	}
}

func TestNativePlanSkillTextWorkspaceKeysStayDistinct(t *testing.T) {
	owner := newNativePlanSkillText(t.Context())
	scope, err := owner.newContext(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ base, value, want string }{
		{"/first", "nested", "/first/nested"},
		{"/second", "nested", "/second/nested"},
		{"/first", "../other", "/other"},
		{"/first", "/absolute//leaf/..", "/absolute"},
		{"/first", "", "/first"},
	} {
		got, err := scope.workspace(tc.base, tc.value)
		if err != nil || got != tc.want {
			t.Fatal("workspace key borrowed different path controls", got, err)
		}
	}
	text, err := admitSkillText("nested", expressionContext{skillText: scope})
	if err != nil || text != "nested" {
		t.Fatal("workspace cache aliased ordinary text", text, err)
	}
}
