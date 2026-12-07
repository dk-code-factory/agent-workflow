package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Literal original Observe body from6b; source witness retained with qualification.
func selectedLedgerOriginalObserve(e *SkillEvidence, plan *SkillInvocation, observation SkillObservation) error {
	if plan == nil || plan.ID == "" || e.PlanID != "" && e.PlanID != plan.ID {
		return fmt.Errorf("skill evidence plan changed")
	}
	if observation.Key == "" || len(observation.Key) > 512 || observation.SessionID == "" || observation.Name != plan.Binding.Name || observation.Arguments != plan.Arguments || len(observation.Raw) == 0 || !json.Valid(observation.Raw) {
		return fmt.Errorf("skill evidence identity is incomplete or mismatched")
	}
	switch observation.Kind {
	case "invocation", "result":
		if observation.CallID == "" {
			return fmt.Errorf("skill invocation/result omitted original call identity")
		}
	case "consumption":
		matched := false
		if plan.Binding.Assets != nil {
			entries, err := plan.Binding.Assets.ManifestEntries()
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entry.Path == plan.Binding.Entry && entry.SHA256 != "" && entry.SHA256 == observation.BodySHA256 {
					matched = true
				}
			}
		}
		if observation.TurnID == "" || !matched {
			return fmt.Errorf("skill consumption omitted original turn or differs from admitted bytes")
		}
	default:
		return fmt.Errorf("unsupported skill evidence kind %q", observation.Kind)
	}
	for _, old := range e.Observations {
		if old.SessionID != observation.SessionID {
			return fmt.Errorf("skill evidence changed original session")
		}
		if old.Key == observation.Key {
			if actionHash(old) != actionHash(observation) {
				return fmt.Errorf("conflicting repeated skill evidence")
			}
			return nil
		}
	}
	if len(e.Observations)+len(e.Children)+len(e.UncertainAttempts) >= MaxSkillObservations {
		return fmt.Errorf("skill evidence observation limit")
	}
	candidate := *e
	candidate.PlanID = plan.ID
	candidate.Observations = append(append([]SkillObservation(nil), e.Observations...), observation)
	data, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	if len(data) > MaxSkillEvidenceBytes {
		return fmt.Errorf("skill evidence exceeds 4 MiB")
	}
	*e = candidate
	return nil
}

func selectedReplayPlan(t *testing.T) (*SkillInvocation, SkillObservation) {
	t.Helper()
	root, _ := suppliedSkillFixture(t)
	source, err := CaptureSkillDirectory(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	bundle, _, _, err := describeAssetInputs(t.Context(), strings.Repeat("1", 32), source.Entries)
	if err != nil {
		t.Fatal(err)
	}
	plan := &SkillInvocation{ID: "original", Binding: *skillBinding(source, bundle), Arguments: "exact"}
	entries, err := bundle.ManifestEntries()
	if err != nil {
		t.Fatal(err)
	}
	hash := ""
	for _, entry := range entries {
		if entry.Path == plan.Binding.Entry {
			hash = entry.SHA256
		}
	}
	if hash == "" {
		t.Fatal("actual captured skill entry missing")
	}
	return plan, SkillObservation{Key: "original", Kind: "consumption", SessionID: "session", TurnID: "turn", Name: plan.Binding.Name, Arguments: plan.Arguments, BodySHA256: hash, Raw: json.RawMessage(`{"original":true}`)}
}

func selectedReplayClone(e *SkillEvidence) *SkillEvidence {
	copy := *e
	copy.Observations = append([]SkillObservation(nil), e.Observations...)
	copy.Children = append([]SkillChildObservation(nil), e.Children...)
	copy.UncertainAttempts = append([]SkillAttemptUncertainty(nil), e.UncertainAttempts...)
	return &copy
}

func selectedReplayEqual(t *testing.T, want, got *SkillEvidence) {
	t.Helper()
	a, errA := json.Marshal(want)
	b, errB := json.Marshal(got)
	if fmt.Sprint(errA) != fmt.Sprint(errB) || !bytes.Equal(a, b) || actionHash(want) != actionHash(got) {
		t.Fatal("original and replay evidence bytes/digest differ", errA, errB)
	}
}

func selectedReplayDeadline(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(func() {
		defer cancel()
		if err := ctx.Err(); err != nil {
			t.Fatal("original differential fixture end", err)
		}
	})
}

func TestSelectedLedgerPublicObserveOriginalOracle(t *testing.T) {
	for _, injury := range []string{"valid", "invocation", "result", "nil-plan", "empty-plan", "foreign-plan", "empty-key", "long-key", "empty-session", "name", "arguments", "empty-raw", "invalid-raw", "missing-call", "missing-turn", "source-hash", "unknown-kind", "foreign-session", "duplicate", "conflicting-duplicate", "numeric-token", "observation-limit", "child-limit", "uncertainty-limit", "byte-limit"} {
		t.Run(injury, func(t *testing.T) {
			selectedReplayDeadline(t)
			plan, first := selectedReplayPlan(t)
			base := &SkillEvidence{}
			if err := selectedLedgerOriginalObserve(base, plan, first); err != nil {
				t.Fatal(err)
			}
			o := first
			o.Key = "second"
			o.Raw = json.RawMessage(`{"escaped":"<>&\u2028","number":1}`)
			switch injury {
			case "invocation", "result":
				o.Kind, o.CallID = injury, "call"
			case "nil-plan":
				plan = nil
			case "empty-plan":
				plan.ID = ""
			case "foreign-plan":
				base.PlanID = "foreign"
			case "empty-key":
				o.Key = ""
			case "long-key":
				o.Key = strings.Repeat("x", 513)
			case "empty-session":
				o.SessionID = ""
			case "name":
				o.Name = "foreign"
			case "arguments":
				o.Arguments = "foreign"
			case "empty-raw":
				o.Raw = nil
			case "invalid-raw":
				o.Raw = json.RawMessage(`{`)
			case "missing-call":
				o.Kind = "invocation"
			case "missing-turn":
				o.TurnID = ""
			case "source-hash":
				o.BodySHA256 = "foreign"
			case "unknown-kind":
				o.Kind = "model-report"
			case "foreign-session":
				o.SessionID = "foreign"
			case "duplicate":
				o = first
			case "conflicting-duplicate":
				o.Key = first.Key
			case "numeric-token":
				base.Observations[0].Raw = json.RawMessage(`{"number":1}`)
				o.Key, o.Raw = first.Key, json.RawMessage(`{"number":1.0}`)
			case "observation-limit":
				for len(base.Observations) < MaxSkillObservations {
					value := first
					value.Key = fmt.Sprint(len(base.Observations))
					base.Observations = append(base.Observations, value)
				}
			case "child-limit":
				base.Children = make([]SkillChildObservation, MaxSkillObservations-1)
			case "uncertainty-limit":
				base.UncertainAttempts = make([]SkillAttemptUncertainty, MaxSkillObservations-1)
			case "byte-limit":
				o.Raw = json.RawMessage(`"` + strings.Repeat("x", MaxSkillEvidenceBytes) + `"`)
			}
			want, got := selectedReplayClone(base), selectedReplayClone(base)
			errWant, errGot := selectedLedgerOriginalObserve(want, plan, o), got.Observe(plan, o)
			if fmt.Sprint(errWant) != fmt.Sprint(errGot) {
				t.Fatal("public Observe error changed", errWant, errGot)
			}
			selectedReplayEqual(t, want, got)
			if errWant != nil {
				selectedReplayEqual(t, base, got)
			}
		})
	}
}

// The raw ledgers below are untrusted replay inputs, not admitted journal credit.
// Actual admitted worker/message/child association is exercised separately below.
func TestSelectedLedgerReplayRetentionAndRefusals(t *testing.T) {
	for _, name := range []string{"empty", "single", "maximum", "overflow-bytes", "overflow-count", "invalid-raw", "foreign-session", "conflicting-key", "equal-duplicate", "child-limit"} {
		t.Run(name, func(t *testing.T) {
			selectedReplayDeadline(t)
			plan, o := selectedReplayPlan(t)
			original := &SkillEvidence{PlanID: plan.ID, Observations: []SkillObservation{o}}
			wantError := false
			switch name {
			case "empty":
				original = &SkillEvidence{}
			case "maximum", "overflow-count":
				count := MaxSkillObservations
				if name == "overflow-count" {
					count++
					wantError = true
				}
				original.Observations = nil
				for i := 0; i < count; i++ {
					value := o
					value.Key = fmt.Sprintf("wide-%03d", i)
					value.Raw = json.RawMessage(`{"number":1.0,"retained":"` + strings.Repeat("x", 32000) + `"}`)
					original.Observations = append(original.Observations, value)
				}
			case "overflow-bytes":
				original.Observations[0].Raw = json.RawMessage(`"` + strings.Repeat("x", MaxSkillEvidenceBytes) + `"`)
				wantError = true
			case "invalid-raw":
				original.Observations[0].Raw = json.RawMessage(`{`)
				wantError = true
			case "foreign-session":
				original.Observations[0].SessionID = "foreign"
				wantError = true
			case "conflicting-key":
				o.Raw = json.RawMessage(`{"original":false}`)
				original.Observations = append(original.Observations, o)
				wantError = true
			case "equal-duplicate":
				original.Observations = append(original.Observations, o)
			case "child-limit":
				original.Children = make([]SkillChildObservation, MaxSkillObservations)
				wantError = true
			}
			want := &SkillEvidence{}
			var oldErr error
			for _, value := range original.Observations {
				if value.SessionID != o.SessionID {
					oldErr = fmt.Errorf("original selected reader session differs")
					break
				}
				if oldErr = selectedLedgerOriginalObserve(want, plan, value); oldErr != nil {
					break
				}
			}
			if oldErr == nil {
				for _, value := range original.Children {
					if oldErr = want.ObserveChild(plan, value); oldErr != nil {
						break
					}
				}
			}
			got, err := replaySelectedNativeLedger(plan, original, o.SessionID)
			if (oldErr != nil) != wantError || (err != nil) != wantError {
				t.Fatal("replay acceptance differs", oldErr, err)
			}
			if err == nil {
				selectedReplayEqual(t, want, got)
				if name == "maximum" {
					b, _ := json.Marshal(got)
					if len(b) < 4_000_000 || len(got.Observations) != MaxSkillObservations {
						t.Fatal("maximum witness not attained", len(b))
					}
				}
				if name == "equal-duplicate" && actionHash(got) == actionHash(original) {
					t.Fatal("duplicate collapse escaped caller's final exact-ledger fence")
				}
			}
		})
	}
}

func TestSelectedLedgerReplayExactEncodedBoundary(t *testing.T) {
	for _, delta := range []int{-1, 0, 1} {
		t.Run(fmt.Sprint(delta), func(t *testing.T) {
			selectedReplayDeadline(t)
			plan, o := selectedReplayPlan(t)
			o.Raw = json.RawMessage(`{"escaped":"<>&\u2028","number":1.0,"pad":""}`)
			original := &SkillEvidence{PlanID: plan.ID, Observations: []SkillObservation{o}}
			encoded, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			padding := strings.Repeat("x", MaxSkillEvidenceBytes+delta-len(encoded))
			o.Raw = json.RawMessage(`{"escaped":"<>&\u2028","number":1.0,"pad":"` + padding + `"}`)
			original.Observations[0] = o
			encoded, err = json.Marshal(original)
			if err != nil || len(encoded) != MaxSkillEvidenceBytes+delta {
				t.Fatal("exact encoded boundary not attained", len(encoded), err)
			}
			want := &SkillEvidence{}
			oldErr := selectedLedgerOriginalObserve(want, plan, o)
			got, newErr := replaySelectedNativeLedger(plan, original, o.SessionID)
			if (oldErr != nil) != (delta > 0) || (newErr != nil) != (delta > 0) {
				t.Fatal("exact retention boundary changed", oldErr, newErr)
			}
			if newErr == nil {
				selectedReplayEqual(t, want, got)
			}
		})
	}
}

func TestSelectedLedgerReplayActualProfiles(t *testing.T) {
	for _, profile := range []string{selectedCodexProfile, "claude-sdk@0.3.334/local-skill-v1", selectedChildProfile} {
		t.Run(profile, func(t *testing.T) {
			runSelectedDependencyCase(t, profile, func(ctx context.Context, s *taskStateService, ac ActionContext) error {
				got, err := selectedDependencyRead(ctx, s, ac)
				if err != nil {
					return err
				}
				var raw []byte
				if err = s.store.db.QueryRowContext(ctx, "SELECT record FROM workers WHERE id=?", got.Dependency.Agent).Scan(&raw); err != nil {
					return err
				}
				var worker Worker
				if err = decodeJSONWithNumbers(raw, &worker); err != nil {
					return err
				}
				// Exercise the combined observation/child limit with the actual
				// admitted required-child ledger, retaining every original child.
				if len(worker.SkillEvidence.Children) != 0 {
					for len(worker.SkillEvidence.Observations)+len(worker.SkillEvidence.Children) < MaxSkillObservations {
						value := worker.SkillEvidence.Observations[0]
						value.Key = fmt.Sprintf("combined-%03d", len(worker.SkillEvidence.Observations))
						if err = selectedLedgerOriginalObserve(worker.SkillEvidence, worker.Skill, value); err != nil {
							return err
						}
					}
					overflow := worker.SkillEvidence.Observations[0]
					overflow.Key = "combined-overflow"
					if selectedLedgerOriginalObserve(worker.SkillEvidence, worker.Skill, overflow) == nil {
						return fmt.Errorf("combined child/observation ceiling was not attained")
					}
				}
				want := &SkillEvidence{}
				for _, value := range worker.SkillEvidence.Observations {
					if err = selectedLedgerOriginalObserve(want, worker.Skill, value); err != nil {
						return err
					}
				}
				for _, value := range worker.SkillEvidence.Children {
					if err = want.ObserveChild(worker.Skill, value); err != nil {
						return err
					}
				}
				replayed, err := replaySelectedNativeLedger(worker.Skill, worker.SkillEvidence, worker.SessionID)
				if err != nil {
					return err
				}
				a, errA := json.Marshal(want)
				b, errB := json.Marshal(replayed)
				if errA != nil || errB != nil || !bytes.Equal(a, b) || actionHash(want) != actionHash(replayed) {
					return fmt.Errorf("actual admitted replay differs: %v %v", errA, errB)
				}
				if actionHash(replayed) != actionHash(worker.SkillEvidence) || replayed.Complete(worker.Skill) != nil {
					return fmt.Errorf("actual admitted ledger not complete or exact")
				}
				return nil
			})
		})
	}
}
