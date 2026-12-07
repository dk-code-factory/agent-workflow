package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// These immutable records were exported only after the complete original037a
// selected reader passed. They are SCRIPTED interpreter/SQLite evidence, not
// runtime-provider evidence or permission to restore a foreign engine build.
func TestCodexPinHistoryLiteralSelectedRows(t *testing.T) {
	for _, name := range []string{"local"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/provider-pin-history/codex-0.172.0-selected-" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var original struct {
				Source     string                                 `json:"source_commit"`
				Worker     Worker                                 `json:"worker"`
				Message    WorkerMessage                          `json:"message"`
				Rows       nativeContinuationFrame                `json:"rows"`
				Projection HelperSelectedNativeDependencyEvidence `json:"projection"`
			}
			if err = decodeJSONWithNumbers(raw, &original); err != nil {
				t.Fatal(err)
			}
			if original.Source != "037a1746c8a39cc09ea77597cfa4b96410ccd86b" {
				t.Fatal("original provenance changed")
			}
			// The frame preserves original raw JSON bytes as base64. The outer
			// pretty-printed convenience fields are not the raw journal witness.
			if len(original.Rows["worker"]) != 1 || len(original.Rows["messages"]) != 1 {
				t.Fatal("original frame differs")
			}
			if err = decodeJSONWithNumbers(original.Rows["worker"][0].Raw, &original.Worker); err != nil {
				t.Fatal(err)
			}
			if err = decodeJSONWithNumbers(original.Rows["messages"][0].Raw, &original.Message); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(original)
			skill, ledger, children, err := selectedNativeLedger(original.Worker, original.Message, original.Rows)
			if err != nil || actionHash(skill) != actionHash(original.Projection.Skill) || actionHash(ledger) != actionHash(original.Projection.Evidence) || actionHash(children) != actionHash(original.Projection.Children) {
				t.Fatal("original selected evidence changed", err)
			}
			after, _ := json.Marshal(original)
			if original.Worker.Skill.Profile != "codex-app-server@0.172.0/local-skill-no-delegation-v1" {
				t.Fatal("old literal profile changed")
			}
			changed := original.Worker
			changed.SessionID = "foreign-session"
			if _, _, _, err := selectedNativeLedger(changed, original.Message, original.Rows); err == nil {
				t.Fatal("foreign session accepted")
			}
			changed = original.Worker
			uncertain := *changed.SkillEvidence
			uncertain.UncertainAttempts = []SkillAttemptUncertainty{{}}
			changed.SkillEvidence = &uncertain
			if _, _, _, err := selectedNativeLedger(changed, original.Message, original.Rows); err == nil {
				t.Fatal("unknown original gained completion")
			}
			if string(before) != string(after) {
				t.Fatal("original rows were rewritten")
			}
		})
	}
}

type codexPinRetainedRouteProbe struct {
	*nativeTaskFixture
	admissions, retained, preflights int
}

func (p *codexPinRetainedRouteProbe) AdmitSkillTask(s *SkillInvocation) (*SkillInvocation, error) {
	p.admissions++
	copy := *s
	return &copy, nil
}
func (p *codexPinRetainedRouteProbe) ValidateRetainedSkillTask(s *SkillInvocation) error {
	p.retained++
	return nil
}
func (p *codexPinRetainedRouteProbe) SkillTaskPreflight(context.Context, *SkillInvocation, string) error {
	p.preflights++
	return fmt.Errorf("current native runtime prerequisite refused")
}
func TestCodexPinHistoryCurrentPreflightPreserved(t *testing.T) {
	for _, profile := range []string{"codex-app-server@0.172.0/local-skill-no-delegation-v1", "codex-app-server@0.173.0/local-skill-no-delegation-v1"} {
		t.Run(profile, func(t *testing.T) {
			probe := &codexPinRetainedRouteProbe{nativeTaskFixture: &nativeTaskFixture{}}
			e := &Executor{Agents: probe}
			p := &SkillInvocation{Version: 1, Profile: profile, Binding: SkillBinding{Assets: &AssetBundle{}}, Model: "gpt-5.4", ContinuationRequiresEvidence: true}
			p.ID = skillPlanID(p)
			err := e.validateRetainedSkill(t.Context(), p)
			if profile == "codex-app-server@0.172.0/local-skill-no-delegation-v1" {
				if err != nil || probe.retained != 1 || probe.admissions != 0 || probe.preflights != 0 {
					t.Fatal("old read gained current admission/preflight", err, probe)
				}
			} else if err == nil || probe.retained != 0 || probe.admissions != 1 || probe.preflights != 1 {
				t.Fatal("current execution prerequisite bypassed", err, probe)
			}
		})
	}
}
