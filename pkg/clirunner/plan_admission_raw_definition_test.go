package clirunner

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestInspectPlanRepeatedRejectedDefinitionsReuseCapturedRawSHA(t *testing.T) {
	// Both raw definitions reach the parser's exact 1 MiB bound, while the
	// complete fixture stays well inside the 32 MiB captured-source allowance.
	definition := func(label string) string {
		header := "name: " + label + "\ndescription: Rejected effort\ninstructions: Inspect only\nreasoning-effort: high\n#"
		return header + strings.Repeat("x", (1<<20)-len(header)-1) + "\n"
	}
	first, second := definition("first"), definition("other")
	rawSHA := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(sum[:])
	}
	firstSHA, secondSHA := rawSHA(first), rawSHA(second)
	if firstSHA == secondSHA {
		t.Fatal("distinct captured sources must have distinct raw identities")
	}
	for _, repetitions := range []int{1, 1000} {
		t.Run(fmt.Sprint(repetitions), func(t *testing.T) {
			request := nativePlanFixture()
			replacePlanSource(&request, "workflows/reviewer.yaml", func(string) string { return first })
			request.Sources = append(request.Sources, PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: "workflows/other.yaml", Mode: 0644, Data: []byte(second)}})
			var workflow strings.Builder
			workflow.WriteString("jobs:\n  review:\n    steps:\n")
			for i := 0; i < repetitions; i++ {
				fmt.Fprintf(&workflow, "      - {id: copy%d, uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}\n", i)
			}
			workflow.WriteString("      - {id: other, uses: agent/run, with: {agent: other.yaml, prompt: Review}}\n")
			replacePlanSource(&request, request.Workflow, func(string) string { return workflow.String() })
			report := inspectTestPlan(t, request)
			if report.Bound || report.Admitted || report.Pending || report.Identity != "" || report.ExecutionAuthority != "none" || len(report.Occurrences) != repetitions+1 {
				t.Fatal("rejected repeated definitions gained authority", report.Diagnostics, len(report.Occurrences))
			}
			// The raw evidence comes from the already computed captured file
			// manifest: only two definition entries/2 MiB, independently of
			// occurrence count. Projection indexes this metadata, never raw
			// definition buffers. No timing threshold or provider call is used.
			sources := map[string]workflows.AssetEntry{}
			for _, source := range report.Sources {
				if source.Path == "workflows/reviewer.yaml" || source.Path == "workflows/other.yaml" {
					sources[source.Path] = source
				}
			}
			if len(sources) != 2 || sources["workflows/reviewer.yaml"].SHA256 != firstSHA || sources["workflows/other.yaml"].SHA256 != secondSHA || sources["workflows/reviewer.yaml"].Size+sources["workflows/other.yaml"].Size != 2<<20 {
				t.Fatal("captured source evidence changed", sources)
			}
			for n, occurrence := range report.Occurrences {
				expected := firstSHA
				if n == repetitions {
					expected = secondSHA
				}
				if occurrence.Status != "unadmitted" || occurrence.Reason != "unsupported_definition_controls" || occurrence.DefinitionSHA256 != expected || occurrence.DefinitionDigest != "" || occurrence.NativePolicy != nil {
					t.Fatal("rejected occurrence lost exact raw source evidence", n, occurrence)
				}
			}
			t.Logf("%d rejected occurrences project two captured definition digests covering %d raw source bytes", len(report.Occurrences), 2<<20)
			// A later capture of the same path with different same-sized bytes
			// must not borrow evidence from this inspection or its sibling.
			changed := strings.Replace(second, "name: other", "name: third", 1)
			replacePlanSource(&request, "workflows/other.yaml", func(string) string { return changed })
			fresh := inspectTestPlan(t, request)
			if fresh.Bound || fresh.Admitted || len(fresh.Occurrences) != repetitions+1 || fresh.Occurrences[0].DefinitionSHA256 != firstSHA || fresh.Occurrences[repetitions].DefinitionSHA256 != rawSHA(changed) || fresh.Occurrences[repetitions].DefinitionSHA256 == secondSHA {
				t.Fatal("raw source evidence escaped its capture or crossed definition paths", fresh.Diagnostics)
			}
		})
	}
}
