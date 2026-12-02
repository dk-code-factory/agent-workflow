package plugins

import (
	"context"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
)

// DispatchReusePlanEvidence is an opt-in projection. Provenance retains the
// exact legacy pure plan. Scoped identities are analysis inputs only; neither
// they nor their equality authorize starting or recovering any execution.
type DispatchReusePlanEvidence struct {
	Version     int                               `json:"version"`
	Kind        string                            `json:"kind"`
	Provenance  *DispatchPurePlanEvidence         `json:"provenance"`
	Occurrences []DispatchOccurrenceReuseEvidence `json:"occurrences"`
}

type DispatchOccurrenceReuseEvidence struct {
	Coordinate string `json:"coordinate"`
	clirunner.PlanOccurrenceReuseEvidence
}

// InspectDispatchPlanReuse uses only the same cold, engine-owned capture and
// evaluator as pure v1. Pending or unverified occurrences carry no reuse key.
func InspectDispatchPlanReuse(ctx context.Context, i DispatchSessionIntent) (*DispatchReusePlanEvidence, error) {
	request, _, err := CaptureDispatchPlan(ctx, i)
	if err != nil {
		return nil, err
	}
	report := clirunner.InspectPlan(ctx, request)
	pure, err := dispatchPurePlanProjection(i, request, report)
	if err != nil {
		return nil, err
	}
	return dispatchReusePlanProjection(pure, report), nil
}

func dispatchReusePlanProjection(pure *DispatchPurePlanEvidence, report clirunner.PlanAdmissionReport) *DispatchReusePlanEvidence {
	p := &DispatchReusePlanEvidence{Version: 1, Kind: "dispatcher-plan-reuse-v1", Provenance: pure, Occurrences: []DispatchOccurrenceReuseEvidence{}}
	for _, o := range report.Occurrences {
		e := clirunner.PlanOccurrenceReuseEvidence{Version: 1, Status: "unverified", Reason: o.Reason, SkillStatus: "unverified"}
		if o.Status == "pending" {
			e.Status = "pending"
		}
		if o.Status == "admitted" && o.ReuseEvidence != nil {
			e = *o.ReuseEvidence
		}
		p.Occurrences = append(p.Occurrences, DispatchOccurrenceReuseEvidence{Coordinate: o.Coordinate, PlanOccurrenceReuseEvidence: e})
	}
	return p
}
