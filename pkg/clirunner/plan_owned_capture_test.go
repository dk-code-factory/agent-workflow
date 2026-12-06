package clirunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Stack inspection is a test-only oracle. No production hook or global counter
// changes classification, cancellation, or the capture implementation.
type ownedCaptureContext struct {
	context.Context
	sourceChecks  int
	atHandoff     func() error
	fired         bool
	handoffChecks int
	fireAt        int
}

func (c *ownedCaptureContext) Err() error {
	var pcs [32]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	direct := ""
	inspector := false
	for {
		f, more := frames.Next()
		if direct == "" {
			direct = f.Function
		}
		if strings.HasSuffix(f.Function, "/clirunner.inspectPlanSelectionInto") {
			inspector = true
		}
		if !more {
			break
		}
	}
	if strings.HasSuffix(direct, "/workflows.CaptureNativePlan") {
		c.sourceChecks++
	}
	if strings.HasSuffix(direct, "/clirunner.capturePlan") && !inspector {
		c.handoffChecks++
	}
	if strings.HasSuffix(direct, "/clirunner.capturePlan") && !inspector && !c.fired && c.atHandoff != nil && (c.fireAt == 0 || c.handoffChecks == c.fireAt) {
		c.fired = true
		return c.atHandoff()
	}
	return c.Context.Err()
}

func oldOwnedCaptureReference(ctx context.Context, request PlanAdmissionRequest) (*capturedPlan, error) {
	report := InspectPlan(ctx, request)
	if !report.Bound {
		return nil, fmt.Errorf("plan_unadmitted")
	}
	sources, err := workflows.CaptureNativePlan(ctx, request.Sources, workflows.NativePlanSelection{Classification: request.InputsClassification, Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace, Envelope: request.Envelope, NativeRole: request.NativeRole})
	if err != nil {
		return nil, err
	}
	record := sources.Record()
	request.Sources, request.Inputs, request.Skills, request.Envelope = record.Sources, record.Selection.Inputs, record.Selection.Skills, record.Selection.Envelope
	captured := &capturedPlan{request: request, sources: sources, identity: report.Identity, build: maps.Clone(report.Build)}
	_, err = captured.executionConfig()
	return captured, err
}
func requireOwnedRecordedBuild(t *testing.T) {
	t.Helper()
	if !recordedPlanEngine() {
		t.Skip("requires actual reviewed recorded clean engine; recorded owned-capture component is qualified separately")
	}
}

func ownedSecretMappingFixture() PlanAdmissionRequest {
	request := nativePlanFixture()
	request.InputsClassification = "nonsecret"
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1, SecretRefs: map[string]string{"github_token": "FIXTURE_TOKEN_REFERENCE"}}
	replacePlanSource(&request, request.Workflow, func(string) string {
		return "on: {workflow_call: {secrets: {github_token: {required: true}}}}\njobs:\n  call:\n    uses: workflows/child.yml\n    secrets: inherit\n"
	})
	addPlanSource(&request, "workflows/child.yml", "on: {workflow_call: {secrets: {github_token: {required: true}}}}\njobs: {work: {steps: [{id: review, uses: agent/run, with: {agent: reviewer.yaml, prompt: Inspect}}]}}\n")
	return request
}

func TestOwnedCapturePrivateInspectorModesAndDetachment(t *testing.T) {
	for _, request := range []PlanAdmissionRequest{nativePlanFixture(), selectedSkillPlanFixture(), reusableCatalogPlanFixture(), ownedSecretMappingFixture()} {
		got := inspectPlanOwned(t.Context(), request, testPlanBuild(), false, nil)
		public := inspectPlan(t.Context(), request, testPlanBuild())
		a, _ := json.Marshal(got.report)
		b, _ := json.Marshal(public)
		if !bytes.Equal(a, b) || !got.report.Bound || got.capture == nil {
			t.Fatal("private/public inspection diverged", got.report)
		}
		before := got.capture.Record()
		view := got.capture.Record()
		view.Sources[0].Input.Data[0] ^= 1
		selection := got.capture.Selection()
		if selection.Inputs != nil {
			selection.Inputs["changed"] = true
		}
		manifest := got.capture.SourceManifest()
		manifest.Entries[0].Path = "foreign"
		data, _ := got.capture.ReadFile(request.Config)
		data[0] ^= 1
		request.Sources[0].Input.Data[0] ^= 1
		if !reflect.DeepEqual(before, got.capture.Record()) {
			t.Fatal("capture buffers escaped")
		}
	}
	request := nativePlanFixture()
	if got := inspectPlanOwned(t.Context(), request, testPlanBuild(), true, nil); got.capture != nil {
		t.Fatal("runtime inspection retained capture")
	}
	component := &workflows.NativeComponentSelection{Workflow: request.Workflow, Job: "review", Step: 1, Classification: "nonsecret"}
	if got := inspectPlanOwned(t.Context(), request, testPlanBuild(), false, component); got.capture != nil {
		t.Fatal("component inspection retained whole-plan capture")
	}
	unknown := testPlanBuild()
	unknown["commit"] = "development"
	if got := inspectPlanOwned(t.Context(), nativePlanFixture(), unknown, false, nil); got.capture != nil || got.report.Bound {
		t.Fatal("unknown engine retained capture")
	}
	request.WorkspaceClassification = "secret"
	if got := inspectPlanOwned(t.Context(), request, testPlanBuild(), false, nil); got.capture != nil {
		t.Fatal("refusal retained capture")
	}
	if got := inspectPlanOwned(t.Context(), nativePlanFixture(), buildinfo.Metadata(), false, nil); !got.report.Bound && got.capture != nil {
		t.Fatal("unbound engine retained capture")
	}
}

func TestOwnedCaptureOriginalReferenceAndSingleSourcePass(t *testing.T) {
	requireOwnedRecordedBuild(t)
	for _, fixture := range []func() PlanAdmissionRequest{nativePlanFixture, selectedSkillPlanFixture, reusableCatalogPlanFixture, ownedSecretMappingFixture} {
		request := fixture()
		fresh := &ownedCaptureContext{Context: t.Context()}
		got, err := capturePlan(fresh, request)
		if err != nil {
			t.Fatal(err)
		}
		oldctx := &ownedCaptureContext{Context: t.Context()}
		old, err := oldOwnedCaptureReference(oldctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if fresh.sourceChecks != len(request.Sources) || oldctx.sourceChecks != 2*len(request.Sources) {
			t.Fatalf("source checks new=%d old=%d sources=%d", fresh.sourceChecks, oldctx.sourceChecks, len(request.Sources))
		}
		a, _ := json.Marshal(got.record())
		b, _ := json.Marshal(old.record())
		if !bytes.Equal(a, b) {
			t.Fatal("capture record/engine/source pairing changed")
		}
		first, err := got.verificationRecord(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		second, err := old.verificationRecord(t.Context())
		if err != nil || !bytes.Equal(first, second) {
			t.Fatal("original verification record changed", err)
		}
		againctx := &ownedCaptureContext{Context: t.Context()}
		again, err := capturePlan(againctx, request)
		if err != nil || again == got || again.sources == got.sources || againctx.sourceChecks != len(request.Sources) {
			t.Fatal("independent observation reused capture", err)
		}
	}
}

func TestOwnedCaptureHandoffMutationsAndCancellationRefuse(t *testing.T) {
	requireOwnedRecordedBuild(t)
	variants := []string{"bytes", "path", "mode", "classification", "order", "credential", "utf8", "input", "skill", "secret-map", "cancel", "deadline", "reentrant", "secret-reference", "marshaler", "second-source", "second-input", "second-cancel"}
	for _, variant := range variants {
		t.Run(variant, func(t *testing.T) {
			request := selectedSkillPlanFixture()
			if variant == "secret-reference" {
				request = ownedSecretMappingFixture()
			}
			ctx := &ownedCaptureContext{Context: t.Context()}
			if strings.HasPrefix(variant, "second-") {
				ctx.fireAt = 2
			}
			called := false
			ctx.atHandoff = func() error {
				switch variant {
				case "bytes", "second-source":
					request.Sources[0].Input.Data[0] ^= 1
				case "path":
					request.Sources[0].Input.Path = "foreign"
				case "mode":
					request.Sources[0].Input.Mode ^= 0100
				case "classification":
					request.Sources[0].Classification = "secret"
				case "order":
					request.Sources[0], request.Sources[1] = request.Sources[1], request.Sources[0]
				case "credential":
					request.Sources[0].Input.Data = []byte("sk-abcdefghijklmnop")
				case "utf8":
					request.Sources[0].Input.Data = []byte{0xff}
				case "input", "second-input":
					request.Inputs["subject"] = json.Number("123")
				case "skill":
					request.Skills[0].Prefix = "foreign"
				case "marshaler":
					request.Inputs["subject"] = planMarshalerTrap{called: &called}
				case "secret-reference":
					request.Envelope.SecretRefs["github_token"] = "FOREIGN_REFERENCE"
				case "secret-map":
					request.Inputs["subject"] = map[string]any{"secret": "sk-abcdefghijklmnop"}
				case "cancel", "second-cancel":
					return context.Canceled
				case "deadline":
					return context.DeadlineExceeded
				case "reentrant":
					inner, err := capturePlan(context.Background(), nativePlanFixture())
					if err != nil || inner == nil {
						t.Fatal("nested independent capture failed", err)
					}
					request.Sources[0].Input.Data[0] ^= 1
				}
				return nil
			}
			got, err := capturePlan(ctx, request)
			if !ctx.fired || got != nil || err == nil {
				t.Fatal("changed/expired handoff accepted", variant, got, err)
			}
			if called {
				t.Fatal("handoff invoked custom marshaler")
			}
			if (variant == "cancel" || variant == "second-cancel") && !errors.Is(err, context.Canceled) || variant == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("lost cancellation", err)
			}
		})
	}
}

func TestOwnedCaptureIndependentConcurrentSelections(t *testing.T) {
	requireOwnedRecordedBuild(t)
	for i := 0; i < 8; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			request := selectedSkillPlanFixture()
			request.Inputs["subject"] = fmt.Sprintf("subject%d", i)
			ctx := &ownedCaptureContext{Context: t.Context()}
			first, err := capturePlan(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			request.Inputs["subject"] = "changed"
			second, err := capturePlan(t.Context(), request)
			if err != nil || first.identity == second.identity {
				t.Fatal("independent inputs shared admission", err)
			}
		})
	}
}

func TestOwnedCaptureAlreadyExpiredRefuses(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if got, err := capturePlan(ctx, nativePlanFixture()); got != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expired context accepted", err)
	}
}
