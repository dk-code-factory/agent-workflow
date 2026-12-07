package workflows

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Rebuild with the existing journal validators. Raw frames remain private and
// retain their exact JSON tokens; a task report never supplies this ledger.
func selectedNativeLedger(worker Worker, message WorkerMessage, frame nativeContinuationFrame) (selectedNativeSkill, selectedNativeEvidence, []selectedNativeChild, error) {
	var skill selectedNativeSkill
	var evidence selectedNativeEvidence
	children := []selectedNativeChild{}
	stage := "profile"
	fail := func() (selectedNativeSkill, selectedNativeEvidence, []selectedNativeChild, error) {
		return skill, evidence, nil, fmt.Errorf("selected dependency %s evidence differs", stage)
	}
	plan, original := worker.Skill, worker.SkillEvidence
	if plan == nil || original == nil || original.PlanID != plan.ID || len(original.UncertainAttempts) != 0 || len(original.Observations)+len(original.Children) > MaxSkillObservations {
		return fail()
	}
	if plan.Effort != "" || plan.Model == "" {
		return fail()
	}
	switch plan.Profile {
	case "codex-app-server@0.172.0/local-skill-no-delegation-v1", "codex-app-server@0.173.0/local-skill-no-delegation-v1":
		if plan.Arguments != "" || len(plan.Children) != 0 || len(plan.EffectiveTools) != 0 || plan.ResolvedEffort != "" || !plan.ContinuationRequiresEvidence {
			return fail()
		}
	case "claude-sdk@0.3.332/local-skill-v1", "claude-sdk@0.3.334/local-skill-v1":
		if len(plan.Children) != 0 || len(plan.EffectiveTools) != 0 || plan.ResolvedEffort != "" || plan.ContinuationRequiresEvidence {
			return fail()
		}
	case "claude-sdk@0.3.332/sonnet46-one-read-child-v1", "claude-sdk@0.3.334/sonnet46-one-read-child-v1":
		if len(plan.Children) != 1 || plan.Model != "claude-sonnet-4-6" || plan.ResolvedEffort != "high" || actionHash(plan.EffectiveTools) != actionHash([]string{"Read"}) || !plan.ContinuationRequiresEvidence {
			return fail()
		}
		child := plan.Children[0]
		if child.Background || child.MaxCalls != 1 || child.MaxTurns != 2 || child.Model != plan.Model || child.Effort != plan.ResolvedEffort || actionHash(child.Tools) != actionHash([]string{"Read"}) {
			return fail()
		}
	default:
		return fail()
	}
	stage = "ledger"
	ledger, err := replaySelectedNativeLedger(plan, original, worker.SessionID)
	if err != nil {
		return fail()
	}
	raw, err := json.Marshal(ledger)
	if err != nil || len(raw) > MaxSkillEvidenceBytes || actionHash(ledger) != actionHash(original) || ledger.InvocationComplete(plan) != nil || ledger.Complete(plan) != nil {
		return fail()
	}
	stage = "manifest"
	entries, err := plan.Binding.Assets.ManifestEntries()
	if err != nil || ValidateAssetEntries(entries) != nil || assetBundleID(entries) != plan.Binding.Assets.ID {
		return fail()
	}
	entryHash := ""
	for _, entry := range entries {
		if entry.Path == plan.Binding.Entry && entry.Kind == "file" {
			entryHash = entry.SHA256
		}
	}
	if entryHash == "" {
		return fail()
	}
	skill = selectedNativeSkill{Identity: actionHash(plan), InvocationID: plan.ID, BindingIdentity: actionHash(plan.Binding), SourceDigest: plan.Binding.SourceDigest, Profile: plan.Profile, EntryContentSHA256: entryHash, ManifestSHA256: selectedNativeDigest("manifest", entries), OccurrenceSHA256: selectedNativeDigest("occurrence", plan.Occurrence), ArgumentsSHA256: selectedNativeDigest("arguments", plan.Arguments), ResourcesSHA256: selectedNativeDigest("resources", plan.Resources), EffectiveToolsSHA256: selectedNativeDigest("effective-tools", plan.EffectiveTools), ChildrenContractSHA256: selectedNativeDigest("children-contract", plan.Children), ResolvedEffort: plan.ResolvedEffort}
	evidence = selectedNativeEvidence{Basis: "original-initial-message", MessageID: message.ID, SessionFingerprint: NativeTaskSessionFingerprint(worker.SessionID), LedgerSHA256: selectedNativeDigest("ledger", ledger), ObservationCount: len(ledger.Observations) + len(ledger.Children), ObservationKindCounts: map[string]int{}, InvocationComplete: true, Complete: true, Observations: []selectedNativeObservation{}}
	for _, o := range ledger.Observations {
		witness := selectedNativeObservation{Kind: o.Kind, KeySHA256: selectedNativeDigest("observation-key", o.Key), SessionFingerprint: NativeTaskSessionFingerprint(o.SessionID), BodySHA256: o.BodySHA256, RawSHA256: selectedNativeDigest("observation-raw", o.Raw)}
		if o.CallID != "" {
			witness.CallIDSHA256 = selectedNativeDigest("call-id", o.CallID)
		}
		if o.TurnID != "" {
			witness.TurnIDSHA256 = selectedNativeDigest("turn-id", o.TurnID)
		}
		evidence.Observations = append(evidence.Observations, witness)
		evidence.ObservationKindCounts[o.Kind]++
	}
	for _, o := range ledger.Children {
		kind := "child/" + o.Kind
		evidence.Observations = append(evidence.Observations, selectedNativeObservation{Kind: kind, KeySHA256: selectedNativeDigest("observation-key", o.Key), SessionFingerprint: NativeTaskSessionFingerprint(o.SessionID), CallIDSHA256: selectedNativeDigest("call-id", o.ParentCallID), RawSHA256: selectedNativeDigest("observation-raw", o.Raw)})
		evidence.ObservationKindCounts[kind]++
	}
	if len(plan.Children) == 0 {
		if len(ledger.Children) != 0 || len(worker.SkillChildPermits) != 0 || len(frame["tools"]) != 0 {
			return fail()
		}
		return skill, evidence, children, nil
	}
	stage = "child-permit"
	if len(worker.SkillChildPermits) != 1 || len(frame["tools"]) != 1 {
		return fail()
	}
	permit := worker.SkillChildPermits[0]
	var originalPermit *SkillChildObservation
	childID := ""
	for i := range ledger.Children {
		o := &ledger.Children[i]
		if o.Kind == "permit" {
			if originalPermit != nil {
				return fail()
			}
			originalPermit = o
		}
		if o.ChildID != "" {
			if childID != "" && childID != o.ChildID {
				return fail()
			}
			childID = o.ChildID
		}
	}
	if originalPermit == nil || childID == "" || permit.InvocationID != message.ID || permit.CallID != originalPermit.ParentCallID || permit.Fingerprint != actionHash([]any{plan.ID, worker.ID, message.ID, *originalPermit}) {
		return fail()
	}
	stage = "child-tool"
	row := frame["tools"][0]
	var tool ToolCallRecord
	if decodeJSONWithNumbers(row.Raw, &tool) != nil {
		return fail()
	}
	stage = "child-tool-sql"
	if row.Key != tool.InvocationID+"\x00"+tool.CallID || row.Meta != continuationMeta(tool.RunID, tool.Generation, tool.InvocationID, tool.CallID, tool.Server, tool.Tool, tool.ArgumentFingerprint, tool.Status) {
		return fail()
	}
	stage = "child-tool-identity"
	if tool.RunID != worker.RunID || tool.Generation != message.Generation || tool.InvocationID != message.ID || tool.CallID != permit.CallID || tool.Server != skillChildServer || tool.Tool != plan.Children[0].Type || tool.ArgumentFingerprint != permit.Fingerprint {
		return fail()
	}
	stage = "child-tool-completion"
	if tool.Status != "completed" || tool.Error != "" || tool.FailureClass != "" || tool.FinishedAt.IsZero() {
		return fail()
	}
	stage = "child-tool-audit"
	// completeSkillChildTx decodes ToolCallRecord.Arguments as any before
	// re-encoding the completed row. Reproduce that exact existing map encoding;
	// numeric JSON tokens remain distinct, while object key order is canonical.
	originalPermitBytes, err := json.Marshal(originalPermit)
	if err != nil {
		return fail()
	}
	var normalizedPermit any
	if decodeJSONWithNumbers(originalPermitBytes, &normalizedPermit) != nil {
		return fail()
	}
	if actionHash(tool.AuditArguments) != actionHash(normalizedPermit) {
		return fail()
	}
	stage = "child-result"
	childBytes, _ := json.Marshal(ledger.Children)
	if !bytes.Equal(tool.Result, childBytes) {
		return fail()
	}
	stage = "child-usage"
	finalUsage := false
	for _, row := range frame["observations"] {
		if row.Key != message.ID+"\x00final" {
			continue
		}
		var usage UsageObservation
		if decodeJSONWithNumbers(row.Raw, &usage) != nil || !validContinuationUsage(usage) || usage.CounterBasis != plan.Profile+"/modelUsage" || !usage.Final || !usage.Complete || usage.CostIncomplete || usage.CounterReset {
			return fail()
		}
		finalUsage = true
	}
	if !finalUsage {
		return fail()
	}
	children = append(children, selectedNativeChild{ContractSHA256: selectedNativeDigest("children-contract", plan.Children), InvocationID: permit.InvocationID, ParentCallFingerprint: selectedNativeDigest("parent-call", permit.CallID), ChildIDFingerprint: selectedNativeDigest("child-id", childID), PermitFingerprint: permit.Fingerprint, Status: tool.Status, ResultSHA256: selectedNativeDigest("child-result", tool.Result), EvidenceSHA256: selectedNativeDigest("child-evidence", ledger.Children), Complete: true})
	return skill, evidence, children, nil
}

// The original full encoding bounds hostile retained input before replay. Each
// item still passes Observe's semantic checks; the caller retains the final full
// encoding, exact original digest and completion checks before publishing.
func replaySelectedNativeLedger(plan *SkillInvocation, original *SkillEvidence, session string) (*SkillEvidence, error) {
	if original == nil {
		return nil, fmt.Errorf("selected dependency ledger is missing")
	}
	raw, err := json.Marshal(original)
	if err != nil || len(raw) > MaxSkillEvidenceBytes {
		return nil, fmt.Errorf("selected dependency ledger exceeds retention limits")
	}
	ledger := &SkillEvidence{}
	for _, o := range original.Observations {
		if o.SessionID != session {
			return nil, fmt.Errorf("selected dependency ledger changed session")
		}
		candidate, added, err := ledger.observationCandidate(plan, o)
		if err != nil {
			return nil, err
		}
		if added {
			*ledger = candidate
		}
	}
	for _, o := range original.Children {
		if o.SessionID != session {
			return nil, fmt.Errorf("selected dependency child changed session")
		}
		if err := ledger.ObserveChild(plan, o); err != nil {
			return nil, err
		}
	}
	return ledger, nil
}
