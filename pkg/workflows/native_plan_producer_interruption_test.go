package workflows

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

// Target a real producer's context checks, not a substituted verifier error.
// Matching the complete frame set distinguishes later revalidation/projection
// from earlier checks of the same bytes. A renamed or unreached producer fails
// the hit assertions rather than silently reducing coverage.
type nativePlanProducerContext struct {
	context.Context
	frames         []string
	hits, at       int
	end            func()
	returnObserved bool // Model interruption immediately after a live check.
}

func (c *nativePlanProducerContext) Err() error {
	observed := c.Context.Err()
	var pcs [48]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	found := map[string]bool{}
	for {
		f, more := frames.Next()
		for _, name := range c.frames {
			if strings.HasSuffix(f.Function, "/pkg/workflows."+name) {
				found[name] = true
			}
		}
		if !more {
			break
		}
	}
	if len(found) == len(c.frames) {
		c.hits++
		if c.hits == c.at {
			c.end()
		}
	}
	if c.returnObserved {
		return observed
	}
	return c.Context.Err()
}
func nativePlanProducerEndingContext(t *testing.T, kind string, frames []string, at int) *nativePlanProducerContext {
	t.Helper()
	if kind == "deadline" {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		t.Cleanup(cancel)
		return &nativePlanProducerContext{Context: ctx, frames: frames, at: at, end: func() { <-ctx.Done() }}
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &nativePlanProducerContext{Context: ctx, frames: frames, at: at, end: cancel}
}

func TestRetainedPureProducerInterruptionThroughActionRecovery(t *testing.T) {
	const skillInputs = "on: {workflow_call: {inputs: {selected: {type: skill, required: true}, subject: {type: string, default: proposal}}}}\n"
	const skillStep = "{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, workspace: nested, skill: {input: selected, arguments: 'Review ${{ inputs.subject }}', resources: [note.txt], evidence: {invocation: required}}}}"
	const catalogStep = "{uses: agent/run, with: {agent: {definitions: {review: reviewer.yaml}, select: review}, prompt: Review}}"
	type producer struct {
		name, root, child string
		frames            []string
		at                int
		skill             bool
	}
	cases := []producer{
		{name: "package-envelope", root: "jobs: {work: {steps: [{argv: [never-dispatched]}]}}", frames: []string{"(*NativePlanCapture).packageManifest", "(*NativePlanCapture).packageSource"}, at: 2},
		{name: "selected-skill-projection", root: skillInputs + "jobs: {work: {steps: [" + skillStep + "]}}", frames: []string{"describeAssetSource", "(*nativePlanSkillProjections).binding", "nativePlanSkill"}, at: 2, skill: true},
		{name: "forwarded-skill-projection", root: skillInputs + "jobs: {call: {uses: workflows/child.yml, with: {selected: '${{ inputs.selected }}', subject: '${{ inputs.subject }}'}}}", child: skillInputs + "jobs: {work: {steps: [" + skillStep + "]}}", frames: []string{"describeAssetSource", "(*nativePlanSkillProjections).binding", "nativePlanForwardedSkill"}, at: 2, skill: true},
		{name: "skill-rendered-text", root: skillInputs + "jobs: {work: {steps: [" + skillStep + "]}}", frames: []string{"(*nativePlanSkillTextContext).construct", "(*nativePlanSkillTextContext).render", "nativePlanSkill"}, at: 2, skill: true},
		{name: "skill-workspace", root: skillInputs + "jobs: {work: {steps: [" + skillStep + "]}}", frames: []string{"(*nativePlanSkillTextContext).construct", "(*nativePlanSkillTextContext).workspace", "nativePlanSkill"}, at: 2, skill: true},
		{name: "catalog-selection", root: "jobs: {work: {steps: [" + catalogStep + "]}}", frames: []string{"renderNativePlanValue", "nativePlanTask"}, at: 2},
		{name: "supported-control-rendering", root: "on: {workflow_call: {inputs: {subject: {type: string, default: proposal}}}}\njobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: '${{ inputs.subject }}'}}]}}", frames: []string{"renderNativePlanValue", "nativePlanTask"}, at: 2},
		{name: "separate-output-revalidation", root: "jobs: {work: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, output: {format: json, schema: {type: object}}}}]}}", frames: []string{"(*nativePlanValidation).step", "nativePlanTask"}, at: 1},
	}
	for _, pc := range cases {
		for _, kind := range []string{"cancel", "deadline"} {
			t.Run(pc.name+"/"+kind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e, store, engine, effects, req := envelopeBoundFixture(t, pc.root, pc.child)
					recaptureEnvelopeFixture(t, &req, engine, func(record *NativePlanRecord) {
						if pc.skill {
							record.Selection.Inputs["selected"] = map[string]any{"directory": "/declared/review"}
							record.Selection.Skills = []NativePlanSkill{{Input: "selected", Prefix: "capture"}}
							record.Sources = append(record.Sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/SKILL.md", Mode: 0644, Data: []byte("---\nname: review\ndescription: Review\n---\nReview\n")}}, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "capture/note.txt", Mode: 0644, Data: []byte("retained note")}})
						}
						if pc.name == "package-envelope" {
							var entries []AssetInput
							var paths []string
							for _, source := range record.Sources {
								entries = append(entries, source.Input)
								paths = append(paths, source.Input.Path)
							}
							bundle, _, _, err := describeAssetSource(t.Context(), entries)
							if err != nil {
								t.Fatal(err)
							}
							record.Selection.Envelope.RequestID = "captured-package-request"
							record.Selection.Envelope.Package = &NativePlanPackage{Paths: paths, Binding: PackageBinding{Version: 1, Name: "fixture", PackageVersion: "1", EngineVersion: "1", Skill: "capture", Workflow: req.Ref, Digest: bundle.ID, Dispatch: &DispatchProvenance{Version: 1, RequestID: record.Selection.Envelope.RequestID, RequestDigest: strings.Repeat("a", 64), WorkspaceDigest: strings.Repeat("b", 64), SourceDigest: strings.Repeat("c", 64), HostDigest: strings.Repeat("d", 64), Skill: "capture"}}}
						}
					})
					run, err := e.Prepare(t.Context(), req)
					if err != nil {
						t.Fatal("prepare actual retained fixture", err)
					}
					recovery, actionStore := durableExecutor(t, actionSource, nil)
					var calls atomic.Int32
					spec := readSpec(&calls)
					validate := func(ctx context.Context) error { return e.VerifyNativePlan(ctx, run.ID) }
					spec.ValidateCheckpoint = func(ctx context.Context, _ ActionContext, _ ActionCheckpoint[actionInput, actionOutput]) error {
						return validate(ctx)
					}
					registerTestAction(t, recovery, spec)
					actionRun, err := recovery.Run(t.Context(), RunRequest{Ref: "workflows/main.yml"})
					if err != nil {
						t.Fatal("initial action", err)
					}
					_, snap, err := actionStore.Load(t.Context(), actionRun.ID)
					if err != nil {
						t.Fatal(err)
					}
					if err := recovery.configureActions(snap.Definitions); err != nil {
						t.Fatal(err)
					}
					before, err := actionStore.ActionAttempts(t.Context(), actionRun.ID)
					if err != nil || len(before) != 1 || before[0].State != "completed" {
						t.Fatal(before, err)
					}
					check := func(ctx context.Context) error {
						return nativePlanReadOnly(t, store, func() error { return recovery.validateActionRecovery(ctx, actionRun.ID, snap) })
					}
					if err := check(t.Context()); err != nil {
						t.Fatal("fresh successful verification", err)
					}
					preflights := engine.preflights.Load()
					noEffects := func() bool {
						engine.target.mu.Lock()
						requests := len(engine.target.requests)
						engine.target.mu.Unlock()
						current, _, err := store.Load(t.Context(), run.ID)
						return err == nil && current.Status == RunStatusQueued && requests == 0 && effects.calls == 0 && engine.nativeCalls.Load() == 0 && engine.preflights.Load() == preflights
					}
					ctx := nativePlanProducerEndingContext(t, kind, pc.frames, pc.at)
					err = check(ctx)
					want := context.Canceled
					if kind == "deadline" {
						want = context.DeadlineExceeded
					}
					if ctx.hits != pc.at || !errors.Is(err, want) || !contextfailure.InterruptionOnly(err) || errors.Is(err, ErrActionIntegrity) {
						t.Fatal("actual pure producer interruption lost", pc.frames, ctx.hits, err)
					}
					after, err := actionStore.ActionAttempts(t.Context(), actionRun.ID)
					if err != nil || actionHash(after) != actionHash(before) || calls.Load() != 1 || !noEffects() {
						t.Fatal("verification mutated/dispatched/resent", calls.Load(), effects.calls, engine.nativeCalls.Load(), err)
					}
					if err := check(t.Context()); err != nil {
						t.Fatal("fresh retry", err)
					}
					// A true source/header mismatch is still integrity, even joined with the
					// just-observed interruption. The invalid capture cannot assert old evidence.
					_, retained, err := store.Load(t.Context(), run.ID)
					if err != nil {
						t.Fatal(err)
					}
					badRecord := req.NativePlan.Capture.Record()
					for i := range badRecord.Sources {
						if badRecord.Sources[i].Input.Path == "workflows/reviewer.yaml" {
							badRecord.Sources[i].Input.Data = []byte(strings.Replace(string(badRecord.Sources[i].Input.Data), "Inspect captured assignment", "Changed captured assignment", 1))
						}
					}
					badCapture, err := CaptureNativePlan(t.Context(), badRecord.Sources, badRecord.Selection)
					if err != nil {
						t.Fatal(err)
					}
					controls, _, _, err := engine.NativePlanControls(t.Context(), req.NativePlan.Capture, req.NativePlan.Engine)
					if err != nil {
						t.Fatal(err)
					}
					drift := badCapture.VerifyEnvelopeSnapshot(t.Context(), req.Ref, *run, retained, controls)
					if drift == nil || contextfailure.InterruptionOnly(drift) {
						t.Fatal("real drift fixture accepted", drift)
					}
					validate = func(context.Context) error { return errors.Join(drift, ctx.Err()) }
					if err := check(t.Context()); !errors.Is(err, ErrActionIntegrity) || contextfailure.InterruptionOnly(err) {
						t.Fatal("independent drift lost priority", err)
					}
					after, err = actionStore.ActionAttempts(t.Context(), actionRun.ID)
					if err != nil || actionHash(after) != actionHash(before) || calls.Load() != 1 || !noEffects() {
						t.Fatal("drift recovery mutated/dispatched/resent", err)
					}
				})
			})
		}
	}
}

func TestNativePlanTaskProducerBudgetRemainsIndependent(t *testing.T) {
	for _, name := range []string{"catalog-render", "validation-budget"} {
		for _, kind := range []string{"cancel", "deadline"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := &Workflow{}
					materialization := newNativePlanMaterialization(t.Context())
					materialization.validation = newNativePlanValidation(t.Context())
					step := Step{Uses: "agent/run", With: map[string]any{"agent": "reviewer.yaml", "prompt": "Review", "output": map[string]any{"format": "json", "schema": map[string]any{"type": "object"}}}}
					var ctx *nativePlanProducerContext
					if name == "catalog-render" {
						step.With["agent"] = map[string]any{"definitions": map[string]any{"review": "reviewer.yaml"}, "select": "review"}
						ctx = nativePlanProducerEndingContext(t, kind, []string{"(*nativePlanInputMaterialization).take", "renderNativePlanValue"}, 1)
						materialization.inputValues.ctx = ctx
						materialization.inputValues.remaining = 0
					} else {
						// Four values are weighed under step's separate validation owner. End
						// the context just after its last live check, before the real budget denial.
						ctx = nativePlanProducerEndingContext(t, kind, []string{"nativePlanOutputWeightChecked", "(*nativePlanValidation).step"}, 4)
						materialization.validation.materialization.ctx = ctx
						materialization.validation.remaining = 0
					}
					ctx.returnObserved = true
					task := nativePlanTask(w, map[string][]byte{"workflows/reviewer.yaml": []byte("name: reviewer\ndescription: Review\ninstructions: Review\n")}, "workflows/main.yml", step, nil, materialization)
					want := "output_materialization_limit"
					if name == "catalog-render" {
						want = "input_materialization_limit"
					}
					if task.Reason != want || task.Pending || materialization.interruption != nil || ctx.hits != ctx.at || ctx.Context.Err() == nil {
						t.Fatal("genuine task budget became interruption", task, ctx.hits, ctx.Context.Err(), materialization.interruption)
					}
				})
			})
		}
	}
}
