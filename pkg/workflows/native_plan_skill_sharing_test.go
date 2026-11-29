package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestNativePlanSkillCaptureAliasesOwnBytesOnce(t *testing.T) {
	payload := []byte(strings.Repeat("retained", 2048))
	sources := []NativePlanSource{
		{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}},
		{Classification: "nonsecret", Input: AssetInput{Path: "capture/note.txt", Mode: 0644, Data: payload}},
		{Classification: "nonsecret", Input: AssetInput{Path: "other/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}},
		{Classification: "nonsecret", Input: AssetInput{Path: "other/note.txt", Mode: 0755, Data: []byte("different")}},
	}
	w := &Workflow{On: WorkflowTriggers{WorkflowCall: &WorkflowCall{Inputs: map[string]Input{}}}}
	selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{}, Workspace: "/workspace"}
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("alias%d", i)
		w.On.WorkflowCall.Inputs[name] = Input{Type: "skill"}
		selection.Inputs[name] = map[string]any{"directory": "/declared/review"}
		selection.Skills = append(selection.Skills, NativePlanSkill{Input: name, Prefix: "capture"})
	}
	w.On.WorkflowCall.Inputs["other"] = Input{Type: "skill"}
	selection.Inputs["other"] = map[string]any{"directory": "/declared/other"}
	selection.Skills = append(selection.Skills, NativePlanSkill{Input: "other", Prefix: "other"})
	captured, err := capturedPlanSkills(t.Context(), w, selection.Inputs, sources, selection)
	if err != nil || len(captured) != 9 {
		t.Fatal("valid capture aliases disappeared", err)
	}
	first := captured["alias0"]
	for i := 1; i < 8; i++ {
		if captured[fmt.Sprintf("alias%d", i)] != first {
			t.Fatal("capture alias rematerialized owned source")
		}
	}
	if first == captured["other"] || first.ContentDigest == captured["other"].ContentDigest || first.SourceDigest == captured["other"].SourceDigest {
		t.Fatal("distinct content/mode capture borrowed another identity")
	}
	before := append([]byte(nil), first.Entries[1].Data...)
	if &first.Entries[1].Data[0] == &payload[0] {
		t.Fatal("capture borrowed mutable caller bytes")
	}
	payload[0] = 'X'
	if !reflect.DeepEqual(first.Entries[1].Data, before) {
		t.Fatal("caller mutation changed owned capture")
	}
	external, err := NewSkillSource(first.Name, first.Entry, first.SourceDigest, first.Entries)
	if err != nil {
		t.Fatal(err)
	}
	first.Entries[1].Data[0] = 'Y'
	if !reflect.DeepEqual(external.Entries[1].Data, before) {
		t.Fatal("external source constructor lost ownership")
	}
}

func TestNativePlanSkillProjectionSharesAssetsAndDetachesControls(t *testing.T) {
	var steps []any
	for i := 0; i < 8; i++ {
		resource := "notes"
		if i >= 6 {
			resource = "notes/0.txt"
		}
		steps = append(steps, map[string]any{"uses": "agent/run", "with": map[string]any{"agent": "reviewer", "prompt": "Review", "model": fmt.Sprintf("model-%d", i), "turns": i + 1, "workspace": fmt.Sprintf("work-%d", i), "skill": map[string]any{"input": "selected", "arguments": fmt.Sprintf("Review-%d", i), "resources": []string{resource}, "children": []any{map[string]any{"name": "reader", "prompt": "Read notes", "description": "Review notes", "tools": []string{"Read"}, "resources": []string{"notes/0.txt"}, "model": "inherit", "max-turns": 2, "max-calls": 1, "background": false}}, "evidence": map[string]any{"invocation": "required", "children": []string{"reader"}}}}})
	}
	wire, err := json.Marshal(map[string]any{"on": map[string]any{"workflow_call": map[string]any{"inputs": map[string]any{"selected": map[string]any{"type": "skill", "required": true}}}}, "jobs": map[string]any{"review": map[string]any{"steps": steps}}})
	if err != nil {
		t.Fatal(err)
	}
	sources := nativePlanCapturedSources(string(wire), "name: reviewer\ndescription: Review\ninstructions: Review\nmodel: source-model\n")
	sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}})
	for i := 0; i < 8; i++ {
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: fmt.Sprintf("capture/notes/%d.txt", i), Mode: 0644, Data: []byte("note")}})
	}
	selection := NativePlanSelection{Classification: "nonsecret", Workspace: "/workspace", Inputs: map[string]any{"selected": map[string]any{"directory": "/declared/review"}}, Skills: []NativePlanSkill{{Input: "selected", Prefix: "capture"}}}
	plan, err := InspectNativePlan(t.Context(), sources, "workflows/main.yml", selection)
	if err != nil || plan == nil || len(plan.Tasks) != 8 {
		t.Fatal("repeated selection lost occurrences", err)
	}
	if len(plan.skillProjections.table.Bindings) != 2 || len(plan.skillProjections.table.Assets) != 10 {
		t.Fatal("projections repeated complete asset entries")
	}
	for _, projection := range plan.skillProjections.table.Bindings {
		if len(projection.Binding.Assets.Entries) != 0 || len(projection.Members) > (len(plan.skillProjections.table.Assets)+7)/8 {
			t.Fatal("distinct projection retained expanded asset arrays")
		}
	}
	for i, task := range plan.Tasks {
		if task.Reason != "" || task.Skill == nil || task.Skill.Model != fmt.Sprintf("model-%d", i) || task.Skill.Arguments != fmt.Sprintf("Review-%d", i) || task.Turns != i+1 || task.Workspace != fmt.Sprintf("work-%d", i) || len(task.Skill.Binding.Assets.Entries) != 0 {
			t.Fatal("compact occurrence lost independent controls", i, task)
		}
		if i > 0 && i < 6 && task.SkillBinding != plan.Tasks[0].SkillBinding {
			t.Fatal("identical projection was not shared")
		}
	}
	first, second := plan.Tasks[0].Skill, plan.Tasks[1].Skill
	first.Resources[0] = "changed"
	first.Children[0].Resources[0] = "changed"
	first.Children[0].Tools[0] = "changed"
	first.Binding.Assets.ID = "changed"
	if second.Resources[0] != "notes" || second.Children[0].Resources[0] != "notes/0.txt" || second.Children[0].Tools[0] != "Read" || second.Binding.Assets.ID == "changed" {
		t.Fatal("occurrence mutation crossed compact headers/controls")
	}
	one, err := plan.SkillBinding(plan.Tasks[0].SkillBinding)
	if err != nil {
		t.Fatal(err)
	}
	two, err := plan.SkillBinding(plan.Tasks[1].SkillBinding)
	if err != nil || !reflect.DeepEqual(one, two) {
		t.Fatal("shared projection lost complete manifest", err)
	}
	one.Assets.Entries[0].Mode = 0
	one.Name = "changed"
	if two.Name != "review" || two.Assets.Entries[0].Mode == 0 {
		t.Fatal("hydrated mutable manifests were shared")
	}
}

func TestNativePlanSkillProjectionBindsCompleteIdentity(t *testing.T) {
	for _, control := range []string{"content", "mode", "provenance", "resources"} {
		t.Run(control, func(t *testing.T) {
			entries := []AssetInput{{Path: "skills/review/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}, {Path: "skills/review/note.txt", Mode: 0644, Data: []byte("note")}}
			original, err := NewSkillSource("review", entries[0].Path, strings.Repeat("a", 64), entries)
			if err != nil {
				t.Fatal(err)
			}
			selection := &SkillSelection{Resources: []string{"note.txt"}}
			projections := newNativePlanSkillProjections()
			before, err := projections.binding(t.Context(), original, selection)
			if err != nil {
				t.Fatal(err)
			}
			provenance := original.SourceDigest
			switch control {
			case "content":
				entries[1].Data = []byte("changed")
			case "mode":
				entries[1].Mode = 0755
			case "provenance":
				provenance = strings.Repeat("b", 64)
			case "resources":
				selection.Resources = nil
			}
			changed, err := NewSkillSource("review", entries[0].Path, provenance, entries)
			if err != nil {
				t.Fatal(err)
			}
			after, err := projections.binding(t.Context(), changed, selection)
			if err != nil || nativePlanSkillBindingID(*before) == nativePlanSkillBindingID(*after) {
				t.Fatal("projection cache borrowed distinct complete source/selection identity", control, err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := projections.binding(ctx, changed, selection); err != context.Canceled {
				t.Fatal("cached projection ignored cancellation", err)
			}
		})
	}
}

func TestNativePlanSkillProjectionRejectsCorruptReferences(t *testing.T) {
	entries := []AssetInput{{Path: "skills/review/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}}
	source, err := NewSkillSource("review", entries[0].Path, strings.Repeat("a", 64), entries)
	if err != nil {
		t.Fatal(err)
	}
	projections := newNativePlanSkillProjections()
	binding, err := projections.binding(t.Context(), source, &SkillSelection{})
	if err != nil {
		t.Fatal(err)
	}
	id := nativePlanSkillBindingID(*binding)
	raw, err := json.Marshal(projections.table)
	if err != nil {
		t.Fatal(err)
	}
	for _, control := range []string{"unknown", "header", "asset", "membership", "noncanonical"} {
		t.Run(control, func(t *testing.T) {
			var table NativePlanSkillBindings
			if err := json.Unmarshal(raw, &table); err != nil {
				t.Fatal(err)
			}
			if actual, err := table.Binding(id); err != nil || !reflect.DeepEqual(actual, binding) {
				t.Fatal("complete projection round trip changed", err)
			}
			ref := id
			projection := table.Bindings[id]
			switch control {
			case "unknown":
				ref = strings.Repeat("f", 64)
			case "header":
				projection.Binding.Name = "changed"
			case "asset":
				table.Assets[0].Mode = 0755
			case "membership":
				projection.Members[0] ^= 1
			case "noncanonical":
				projection.Members = append(projection.Members, 0)
			}
			table.Bindings[id] = projection
			if _, err := table.Binding(ref); err == nil || err.Error() != "invalid_skill_binding" {
				t.Fatal("corrupt projection retained complete identity", control, err)
			}
		})
	}
}
