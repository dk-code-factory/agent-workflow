package workflows

import (
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestStepFormsValidationAndInspection(t *testing.T) {
	for _, tt := range []struct {
		name, source, inspectionError string
		boundaries                    []string
		tasks                         int
		reason                        string
	}{
		{name: "argv", source: "{argv: [forbidden-live-command]}", boundaries: []string{"command"}},
		{name: "shell", source: "{run: forbidden-live-command, shell: sh}", boundaries: []string{"command"}},
		{name: "docker", source: "{uses: 'docker://fixture:locked'}", boundaries: []string{"container"}},
		{name: "structured helper", source: "{uses: 'docker://fixture:locked', protocol: action-v1, effect: read_only, input-schema: {type: object}, output-schema: {type: object}}", boundaries: []string{"container-action"}},
		{name: "agent", source: "{uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect}}", tasks: 1},
		{name: "dynamic agent", source: "{uses: agent/run, if: 'true', with: {agent: reviewer.yaml, prompt: Inspect, model: '${{ steps.previous.outputs.model }}'}}", tasks: 1, reason: "unresolved_parameters"},
		{name: "conditional agent", source: "{uses: agent/run, if: 'true', with: {agent: reviewer.yaml, prompt: Inspect}}", tasks: 1, reason: "unresolved_condition"},
		{name: "conversation", source: "{conversation: [builder, reviewer], finishBy: reviewer, prompt: Discuss}", tasks: 1, reason: "unresolved_conversation"},
		{name: "parallel", source: "{parallel: [{argv: [forbidden-live-command]}, {argv: [forbidden-live-command]}]}", boundaries: []string{"command", "command"}},
		{name: "sequence", source: "{sequence: [{argv: [forbidden-live-command]}]}", boundaries: []string{"command"}},
		{name: "registered action", source: "{uses: action/capture, with: {value: hello}}", boundaries: []string{"registered-action"}},
		{name: "input gate", source: "{uses: input/wait, with: {prompt: Choose, evidence-id: fixture}}", boundaries: []string{"external-input"}},
		{name: "controller admission differs", source: "{uses: workspace/create}", inspectionError: "unsupported_controller_action_envelope"},
		{name: "lifecycle wrapper", source: "{argv: [forbidden-live-command], finally: [{argv: [forbidden-live-command]}]}", boundaries: []string{"command", "command"}},
		{name: "checklist admission differs", source: "{uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect, checklist: {max-retries: 0, stages: [{argv: [forbidden-live-command]}]}}}", inspectionError: "unsupported_checklist_envelope"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := "jobs: {work: {steps: [" + tt.source + "]}}\n"
			w, err := Parse([]byte(source))
			if err != nil {
				t.Fatal(err)
			}
			if err := Validate(w); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			registry := &ActionRegistry{}
			if err := RegisterAction(registry, "capture", readSpec(&calls)); err != nil {
				t.Fatal(err)
			}
			selection := NativePlanSelection{Classification: "nonsecret", Envelope: &NativePlanEnvelope{Version: 1, BoundaryIdentity: "no-execution", ApplicationActions: map[string]ActionContract{"capture": registry.freeze()["capture"].contract}}}
			capture, err := CaptureNativePlan(t.Context(), []NativePlanSource{
				{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte(source)}},
				{Classification: "nonsecret", Input: AssetInput{Path: "workflows/reviewer.yaml", Mode: 0644, Data: []byte("name: reviewer\ndescription: Inspect\ninstructions: Inspect captured source\n")}},
			}, selection)
			if err != nil {
				t.Fatal(err)
			}
			identity := actionHash(capture.Record())
			plan, err := capture.Inspect(t.Context(), "workflows/main.yml")
			if tt.inspectionError != "" {
				if err == nil || err.Error() != tt.inspectionError || plan != nil {
					t.Fatalf("got %v, %v; want %s", plan, err, tt.inspectionError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var boundaries []string
			for _, b := range plan.Boundaries {
				boundaries = append(boundaries, b.Kind)
				if b.Status != "pending_execution_admission" || b.Identity == "" || b.Coordinate == "" {
					t.Fatalf("boundary lost its pending identity: %+v", b)
				}
			}
			if !reflect.DeepEqual(boundaries, tt.boundaries) || len(plan.Tasks) != tt.tasks {
				t.Fatalf("boundaries=%v tasks=%+v", boundaries, plan.Tasks)
			}
			if tt.tasks != 0 && plan.Tasks[0].Reason != tt.reason {
				t.Fatalf("task reason=%q, want %q", plan.Tasks[0].Reason, tt.reason)
			}
			if actionHash(capture.Record()) != identity || calls.Load() != 0 {
				t.Fatal("inspection changed capture identity or invoked the action")
			}
		})
	}
}

func TestStepFormConflictsKeepAdmissionDiagnostics(t *testing.T) {
	for _, tt := range []struct{ name, step, diagnostic string }{
		{"command and agent", "{argv: [forbidden-live-command], uses: agent/run}", "commands cannot have uses"},
		{"command and action", "{argv: [forbidden-live-command], uses: action/capture}", "commands cannot have uses"},
		{"command and input", "{argv: [forbidden-live-command], uses: input/wait}", "commands cannot have uses"},
		{"command and docker", "{argv: [forbidden-live-command], uses: 'docker://fixture:locked'}", "Docker steps cannot combine"},
		{"conversation and agent", "{conversation: [builder, reviewer], uses: agent/run}", "conversation cannot combine"},
		{"block and command", "{parallel: [{argv: [forbidden-live-command]}], argv: [forbidden-live-command]}", "block cannot combine"},
		{"block kinds", "{parallel: [{argv: [forbidden-live-command]}], sequence: [{argv: [forbidden-live-command]}]}", "block cannot combine"},
		{"unknown protocol", "{uses: 'docker://fixture:locked', protocol: unknown}", "unsupported container protocol"},
		{"helper and lifecycle", "{uses: 'docker://fixture:locked', protocol: action-v1, finally: [{argv: [forbidden-live-command]}]}", "lifecycle handlers support agent and command steps only"},
		{"input and checklist", "{uses: input/wait, with: {checklist: {}}}", "checklist requires agent/run"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w, err := Parse([]byte("jobs: {work: {steps: [" + tt.step + "]}}\n"))
			if err == nil {
				err = Validate(w)
			}
			if err == nil || !strings.Contains(err.Error(), tt.diagnostic) {
				t.Fatalf("got %v, want %q", err, tt.diagnostic)
			}
		})
	}
}
