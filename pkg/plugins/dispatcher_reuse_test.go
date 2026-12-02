package plugins

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
)

func TestDispatchReuseProjectionHoldsPendingUnverifiedAndUnsupported(t *testing.T) {
	trusted := &clirunner.PlanOccurrenceReuseEvidence{Version: 1, Status: "admitted", Identity: strings.Repeat("a", 64), RuntimeIdentity: strings.Repeat("b", 64), WorkspaceIdentity: strings.Repeat("c", 64), SkillStatus: "none"}
	report := clirunner.PlanAdmissionReport{Occurrences: []clirunner.PlanOccurrenceEvidence{
		{Coordinate: "admitted", Status: "admitted", ReuseEvidence: trusted},
		{Coordinate: "pending", Status: "pending", ReuseEvidence: trusted, Reason: "runtime_dependent"},
		{Coordinate: "unverified", Status: "unadmitted", ReuseEvidence: trusted, Reason: "engine_identity_unverified"},
		{Coordinate: "unsupported", Status: "admitted", ReuseEvidence: &clirunner.PlanOccurrenceReuseEvidence{Version: 1, Status: "unsupported", Reason: "managed_build_identity_unverified", SkillStatus: "none"}},
		{Coordinate: "missing", Status: "admitted"},
	}}
	pure := &DispatchPurePlanEvidence{Kind: "dispatcher-plan-pure-v1"}
	p := dispatchReusePlanProjection(pure, report)
	if p.Provenance != pure || len(p.Occurrences) != 5 || p.Occurrences[0].Identity != trusted.Identity {
		t.Fatal("lost legacy provenance or trusted scoped evidence", p)
	}
	for _, i := range []int{1, 2, 3, 4} {
		if p.Occurrences[i].Identity != "" || p.Occurrences[i].RuntimeIdentity != "" || p.Occurrences[i].WorkspaceIdentity != "" || p.Occurrences[i].SkillIdentity != "" {
			t.Fatal("held occurrence borrowed admitted identities", p.Occurrences[i])
		}
	}
	if p.Occurrences[1].Status != "pending" || p.Occurrences[2].Status != "unverified" || p.Occurrences[3].Status != "unsupported" || p.Occurrences[4].Status != "unverified" {
		t.Fatal("missing explicit held status", p)
	}
	old, _ := json.Marshal(pure)
	if strings.Contains(string(old), "reuse") || strings.Contains(string(old), "runtime_identity") {
		t.Fatal("opt-in projection changed legacy API")
	}
}
