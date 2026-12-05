package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

type initialEnvelopeEngine struct {
	*envelopeExecutionEngine
	pins, discoveries, factories int
}

func (r *initialEnvelopeEngine) PinRoles(context.Context) (json.RawMessage, error) {
	r.pins++
	return nil, nil
}
func (r *initialEnvelopeEngine) DiscoverRoles(context.Context) (json.RawMessage, error) {
	r.discoveries++
	return nil, nil
}
func (r *initialEnvelopeEngine) RunnerForRoles(json.RawMessage) (AgentRunner, error) {
	r.factories++
	return r, nil
}

type initialEnvelopeBoundary struct {
	boundCommandBoundary
	identity string
	pins     int
}

func (b *initialEnvelopeBoundary) NativePlanBoundaryIdentity() string { return b.identity }
func (b *initialEnvelopeBoundary) CheckPolicy(runtimeexec.Policy) error {
	b.pins++
	return nil
}

// A historical embedding verifier without the source-only gate cannot attest
// fresh envelope admission merely because it knows retained verification.
type retainedOnlyEnvelopeVerifier struct{ NativePlanVerifier }

func TestNativeEnvelopeInitialAdmissionRejectsBeforeSetupAndPersistence(t *testing.T) {
	for _, mode := range []string{"run", "prepare"} {
		for _, mismatch := range []string{"identity", "installed-engine", "installed-boundary", "installed-retained-only", "valid-installed"} {
			t.Run(mode+"/"+mismatch, func(t *testing.T) {
				e, store, engine, _, req := envelopeBoundFixture(t, "jobs: {work: {steps: [{id: command, run: forbidden-live-command, shell: sh}]}}", "")
				observed := &initialEnvelopeEngine{envelopeExecutionEngine: engine}
				boundary := &initialEnvelopeBoundary{identity: "deterministic-command-fixture-v1"}
				e.Agents, e.Boundary = observed, boundary
				installed := *e
				switch mismatch {
				case "identity":
					req.NativePlan.ExpectedIdentity = strings.Repeat("0", 64)
				case "installed-engine":
					foreign := &envelopeExecutionEngine{boundExecutionEngine: boundExecutionEngine{source: strings.Repeat("f", 64)}}
					installed.Agents = foreign
				case "installed-boundary":
					installed.Boundary = &initialEnvelopeBoundary{identity: "another-installed-boundary"}
				case "installed-retained-only":
					store.configureNativePlanVerifier(retainedOnlyEnvelopeVerifier{NativePlanVerifier: engine})
				}
				if mismatch != "identity" && mismatch != "installed-retained-only" {
					if err := installed.ConfigureNativePlanVerification(); err != nil {
						t.Fatal(err)
					}
				}
				var run *Run
				var err error
				if mode == "run" {
					run, err = e.Run(t.Context(), req)
				} else {
					run, err = e.Prepare(t.Context(), req)
				}
				if mismatch == "valid-installed" {
					if err != nil || run == nil || observed.pins != 1 || observed.discoveries != 1 || engine.preflights.Load() != 1 {
						t.Fatal("compatible installed policy rejected", run, err, observed, engine.preflights.Load())
					}
					if _, _, err := store.Load(t.Context(), run.ID); err != nil {
						t.Fatal("acknowledged run is not readable by installed policy", err)
					}
					return
				}
				if err == nil || run != nil || observed.pins != 0 || observed.discoveries != 0 || observed.factories != 0 || boundary.pins != 0 || boundary.calls != 0 || engine.preflights.Load() != 0 || engine.secretReads.Load() != 0 || engine.imminent.Load() != 0 {
					t.Fatal("invalid initial authority crossed setup/effect boundary", run, err, observed, boundary, engine.preflights.Load(), engine.secretReads.Load())
				}
				for _, table := range []string{"runs", "helper_assets", "run_helper_assets", "executions"} {
					var count int
					if err := store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != 0 {
						t.Fatal("rejection persisted state", table, count, err)
					}
				}
				files := 0
				if err := filepath.WalkDir(filepath.Join(store.Dir, "assets"), func(name string, entry os.DirEntry, err error) error {
					if os.IsNotExist(err) {
						return nil
					}
					if err != nil {
						return err
					}
					if !entry.IsDir() {
						files++
					}
					return nil
				}); err != nil || files != 0 {
					t.Fatal(fmt.Sprintf("initial rejection staged %d asset files", files), err)
				}
			})
		}
	}
}

func TestNativeEnvelopePendingModelCannotAdmitChecklist(t *testing.T) {
	for _, mode := range []string{"run", "prepare"} {
		t.Run(mode, func(t *testing.T) {
			source := "jobs: {work: {steps: [{id: previous, run: fixture-command, shell: sh}, {id: native, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect, model: '${{ steps.previous.outputs.model }}', checklist: {max-retries: 1, stages: [{argv: [echo, verify]}]}}}]}}"
			workflow, err := Parse([]byte(source))
			if err != nil {
				t.Fatal(err)
			}
			if err := Validate(workflow); err != nil {
				t.Fatal("fixture checklist must be valid ordinary workflow syntax", err)
			}
			e, store, engine, _, req := envelopeBoundFixture(t, source, "")
			observed := &initialEnvelopeEngine{envelopeExecutionEngine: engine}
			boundary := &initialEnvelopeBoundary{identity: "deterministic-command-fixture-v1"}
			e.Agents, e.Boundary = observed, boundary
			if plan, err := req.NativePlan.Capture.Inspect(t.Context(), req.Ref); err == nil {
				for _, task := range plan.Tasks {
					if task.Pending || task.Reason == "" {
						t.Fatal("unsupported checklist received pending authority", task)
					}
				}
			}
			var run *Run
			err = nil
			if mode == "run" {
				run, err = e.Run(t.Context(), req)
			} else {
				run, err = e.Prepare(t.Context(), req)
			}
			if err == nil || run != nil || observed.pins != 0 || observed.discoveries != 0 || observed.factories != 0 || boundary.pins != 0 || boundary.calls != 0 || engine.preflights.Load() != 0 || engine.secretReads.Load() != 0 || engine.imminent.Load() != 0 {
				t.Fatal("pending checklist reached setup or dispatch", run, err, observed, boundary)
			}
			var runs, assets int
			if err := store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM runs").Scan(&runs); err != nil {
				t.Fatal(err)
			}
			if err := store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM helper_assets").Scan(&assets); err != nil || runs != 0 || assets != 0 {
				t.Fatal("unsupported checklist persisted admission", runs, assets, err)
			}
		})
	}
}

func TestNativeEnvelopePendingModelCannotHideInvalidTurns(t *testing.T) {
	for _, mode := range []string{"run", "prepare"} {
		t.Run(mode, func(t *testing.T) {
			source := "on: {workflow_call: {inputs: {turns: {type: number, default: 4.5}}}}\njobs: {work: {steps: [{id: previous, run: fixture-command, shell: sh}, {id: native, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect, model: '${{ steps.previous.outputs.model }}', turns: '${{ inputs.turns }}'}}]}}"
			workflow, err := Parse([]byte(source))
			if err != nil {
				t.Fatal(err)
			}
			if err := Validate(workflow); err != nil {
				t.Fatal("fixture turns must be valid ordinary workflow syntax", err)
			}
			e, store, engine, _, req := envelopeBoundFixture(t, source, "")
			observed := &initialEnvelopeEngine{envelopeExecutionEngine: engine}
			boundary := &initialEnvelopeBoundary{identity: "deterministic-command-fixture-v1"}
			e.Agents, e.Boundary = observed, boundary
			if plan, err := req.NativePlan.Capture.Inspect(t.Context(), req.Ref); err == nil {
				for _, task := range plan.Tasks {
					if task.Pending || task.Reason == "" {
						t.Fatal("unsupported turns received pending authority", task)
					}
				}
			}
			var run *Run
			err = nil
			if mode == "run" {
				run, err = e.Run(t.Context(), req)
			} else {
				run, err = e.Prepare(t.Context(), req)
			}
			if err == nil || run != nil || observed.pins != 0 || observed.discoveries != 0 || observed.factories != 0 || boundary.pins != 0 || boundary.calls != 0 || engine.preflights.Load() != 0 || engine.secretReads.Load() != 0 || engine.imminent.Load() != 0 {
				t.Fatal("pending turns reached setup or dispatch", run, err, observed, boundary)
			}
			var runs, assets int
			if err := store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM runs").Scan(&runs); err != nil {
				t.Fatal(err)
			}
			if err := store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM helper_assets").Scan(&assets); err != nil || runs != 0 || assets != 0 {
				t.Fatal("unsupported turns persisted admission", runs, assets, err)
			}
		})
	}
}
