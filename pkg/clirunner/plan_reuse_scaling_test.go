package clirunner

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func planReuseSharedInstructionsFixture(occurrences, instructionBytes int) PlanAdmissionRequest {
	request := nativePlanFixture()
	replacePlanSource(&request, "role.md", func(string) string { return strings.Repeat("x", instructionBytes) })
	var workflow strings.Builder
	workflow.WriteString("jobs:\n  review:\n    steps:\n")
	for i := 0; i < occurrences; i++ {
		fmt.Fprintf(&workflow, "      - id: task%d\n        uses: agent/run\n        with: {agent: reviewer.yaml, prompt: Review}\n", i)
	}
	replacePlanSource(&request, request.Workflow, func(string) string { return workflow.String() })
	return request
}

func measurePlanReuseInspectionBytes(t *testing.T, request PlanAdmissionRequest) uint64 {
	t.Helper()
	build, ctx := testPlanBuild(), t.Context()
	// Warm reflection/JSON metadata before measuring, and collect between
	// samples so a previous large JSON buffer cannot disguise repeated copying.
	warm := inspectPlan(ctx, request, build)
	if !warm.Admitted {
		t.Fatal("scaling fixture not admitted", warm.Diagnostics)
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	report := inspectPlan(ctx, request, build)
	runtime.ReadMemStats(&after)
	if !report.Admitted || len(report.Occurrences) != len(warm.Occurrences) {
		t.Fatal("scaling inspection failed")
	}
	runtime.KeepAlive(report)
	return after.TotalAlloc - before.TotalAlloc
}

func TestPlanReuseSharedRoleInstructionsDoNotMultiplyAllocations(t *testing.T) {
	// Exercise the complete legacy inspection path, including capture and global
	// identity generation. Compare incremental allocation for the same 1 MiB role
	// file with one versus 64 small occurrences. A full per-occurrence role JSON
	// preimage costs over 64 MiB here even without a second prefixed buffer.

	smallOne := measurePlanReuseInspectionBytes(t, planReuseSharedInstructionsFixture(1, 16))
	largeOne := measurePlanReuseInspectionBytes(t, planReuseSharedInstructionsFixture(1, 1<<20))
	smallMany := measurePlanReuseInspectionBytes(t, planReuseSharedInstructionsFixture(64, 16))
	largeMany := measurePlanReuseInspectionBytes(t, planReuseSharedInstructionsFixture(64, 1<<20))
	oneCost := int64(largeOne) - int64(smallOne)
	manyCost := int64(largeMany) - int64(smallMany)
	t.Logf("incremental shared 1 MiB instructions: one occurrence=%d bytes; 64 occurrences=%d bytes", oneCost, manyCost)
	// The generous fixed allowance tolerates capture/JSON buffer size classes;
	// it is far below the 63 additional full role serializations being rejected.
	if manyCost > oneCost+16<<20 {
		t.Fatalf("shared role instructions were copied per occurrence: one=%d, 64=%d", oneCost, manyCost)
	}
}

func TestPlanReuseSharedRuntimeKeepsOccurrenceControlsIndependent(t *testing.T) {
	request := planReuseSharedInstructionsFixture(64, 1<<20)
	baseline := inspectTestPlan(t, request)
	first := reuseOccurrence(t, baseline)
	for _, o := range baseline.Occurrences {
		if o.ReuseEvidence == nil || *o.ReuseEvidence != first {
			t.Fatal("equivalent occurrences acquired different relevant evidence")
		}
	}
	small := inspectTestPlan(t, planReuseSharedInstructionsFixture(64, 16))
	if reuseOccurrence(t, small).RuntimeIdentity == first.RuntimeIdentity {
		t.Fatal("shared instruction bytes stopped invalidating runtime evidence")
	}
	for _, control := range []string{"model", "workspace", "instructions"} {
		t.Run(control, func(t *testing.T) {
			changed := planReuseSharedInstructionsFixture(64, 1<<20)
			old, replacement := "with: {agent: reviewer.yaml, prompt: Review}", ""
			switch control {
			case "model":
				replacement = "with: {agent: reviewer.yaml, prompt: Review, model: occurrence-model}"
			case "workspace":
				replacement = "with: {agent: reviewer.yaml, prompt: Review, workspace: child}"
			case "instructions":
				replacement = "with: {agent: other.yaml, prompt: Review}"
				changed.Sources = append(changed.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: "workflows/other.yaml", Mode: 0644, Data: []byte("name: other\ndescription: Other definition\ninstructions: Different occurrence instructions\ntool-policy: read-only\n")}})
			}
			replacePlanSource(&changed, changed.Workflow, func(s string) string {
				last := strings.LastIndex(s, old)
				return s[:last] + strings.Replace(s[last:], old, replacement, 1)
			})
			report := inspectTestPlan(t, changed)
			if !report.Admitted || len(report.Occurrences) != 64 {
				t.Fatal("changed occurrence not admitted", report.Diagnostics)
			}
			for i, o := range report.Occurrences {
				if o.ReuseEvidence == nil {
					t.Fatal("missing occurrence evidence", i)
				}
				if (o.ReuseEvidence.Identity == first.Identity) != (i < 63) {
					t.Fatal("shared runtime hid or spread occurrence change", control, i)
				}
			}
		})
	}
}

// Keep raw captured definition size identical in both cases. The legacy
// evaluator still hashes definition.Bytes per occurrence; moving the padding
// between description and instructions isolates the scoped producer's added
// instruction work from that existing whole-definition allocation cost.
func planReuseSharedDefinitionFixture(occurrences int, largeInstructions bool) PlanAdmissionRequest {
	request := planReuseSharedInstructionsFixture(occurrences, 16)
	description, instructions := strings.Repeat("d", 900<<10), strings.Repeat("x", 16)
	if largeInstructions {
		description, instructions = strings.Repeat("d", 16), strings.Repeat("x", 900<<10)
	}
	replacePlanSource(&request, "workflows/reviewer.yaml", func(string) string {
		return "name: reviewer\ndescription: " + description + "\ninstructions: " + instructions + "\ntool-policy: read-only\n"
	})
	return request
}

func TestPlanReuseSharedDefinitionInstructionsDoNotMultiplyAllocations(t *testing.T) {
	metadataOne := measurePlanReuseInspectionBytes(t, planReuseSharedDefinitionFixture(1, false))
	instructionsOne := measurePlanReuseInspectionBytes(t, planReuseSharedDefinitionFixture(1, true))
	metadataMany := measurePlanReuseInspectionBytes(t, planReuseSharedDefinitionFixture(64, false))
	instructionsMany := measurePlanReuseInspectionBytes(t, planReuseSharedDefinitionFixture(64, true))
	oneCost := int64(instructionsOne) - int64(metadataOne)
	manyCost := int64(instructionsMany) - int64(metadataMany)
	t.Logf("incremental 900 KiB definition instructions versus same-size metadata: one occurrence=%d bytes; 64 occurrences=%d bytes", oneCost, manyCost)
	if manyCost > oneCost+(16<<20) {
		t.Fatalf("scoped reuse recopied shared definition instructions: one=%d, 64=%d", oneCost, manyCost)
	}
}

func TestPlanReuseDefinitionInstructionScopeAcrossAliasesAndSources(t *testing.T) {
	fixture := func() PlanAdmissionRequest {
		request := planReuseSharedDefinitionFixture(4, true)
		for i := range request.Sources {
			if request.Sources[i].Input.Path == "workflows/reviewer.yaml" {
				request.Sources[i].Input.Path = "workflows/reviewer/agent.yaml"
				other := request.Sources[i]
				other.Input.Path = "workflows/other.yaml"
				other.Input.Data = []byte(strings.Replace(string(other.Input.Data), "description: "+strings.Repeat("d", 16), "description: different metadata", 1))
				request.Sources = append(request.Sources, other)
				break
			}
		}
		replacePlanSource(&request, request.Workflow, func(string) string {
			return "jobs: {review: {steps: [" +
				"{uses: agent/run, with: {agent: reviewer, prompt: Review}}," +
				"{uses: agent/run, with: {agent: reviewer/agent.yaml, prompt: Review}}," +
				"{uses: agent/run, with: {agent: other.yaml, prompt: Review}}," +
				"{uses: agent/run, with: {agent: other.yaml, prompt: Review}}]}}\n"
		})
		return request
	}
	baseline := inspectTestPlan(t, fixture())
	first := reuseOccurrence(t, baseline)
	for i, o := range baseline.Occurrences {
		if o.ReuseEvidence == nil || o.ReuseEvidence.Identity != first.Identity {
			t.Fatal("source alias or unrelated definition metadata entered scoped identity", i)
		}
	}
	for _, variant := range []string{"instructions", "metadata", "source-name", "occurrence-model"} {
		t.Run(variant, func(t *testing.T) {
			request := fixture()
			switch variant {
			case "instructions":
				replacePlanSource(&request, "workflows/other.yaml", func(s string) string {
					return strings.Replace(s, "instructions: "+strings.Repeat("x", 900<<10), "instructions: "+strings.Repeat("y", 900<<10), 1)
				})
			case "metadata":
				replacePlanSource(&request, "workflows/other.yaml", func(s string) string { return strings.Replace(s, "different metadata", "changed metadata", 1) })
			case "source-name":
				for i := range request.Sources {
					if request.Sources[i].Input.Path == "workflows/reviewer/agent.yaml" {
						request.Sources[i].Input.Path = "workflows/moved/agent.yaml"
					}
				}
				replacePlanSource(&request, request.Workflow, func(s string) string { return strings.ReplaceAll(s, "agent: reviewer", "agent: moved") })
			case "occurrence-model":
				replacePlanSource(&request, request.Workflow, func(s string) string {
					return strings.Replace(s, "agent: reviewer/agent.yaml, prompt: Review", "agent: reviewer/agent.yaml, prompt: Review, model: occurrence-model", 1)
				})
			}
			report := inspectTestPlan(t, request)
			if !report.Admitted || len(report.Occurrences) != 4 || report.Identity == baseline.Identity {
				t.Fatal("changed definition fixture not independently admitted", report.Diagnostics)
			}
			for i, o := range report.Occurrences {
				changed := variant == "instructions" && i >= 2 || variant == "occurrence-model" && i == 1
				if o.ReuseEvidence == nil || (o.ReuseEvidence.Identity != first.Identity) != changed {
					t.Fatal("instruction memoization hid or spread relevant change", variant, i)
				}
			}
		})
	}
}
