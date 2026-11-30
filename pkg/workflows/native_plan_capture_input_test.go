package workflows

import (
	"context"
	"errors"
	"testing"
)

func nativeInputCaptureFixture(t *testing.T, call bool) *NativePlanCapture {
	t.Helper()
	job := "jobs: {work: {steps: [{run: echo retained, shell: sh}]}}"
	if call {
		job = "jobs: {work: {uses: workflows/child.yml, with: {payload: '${{ inputs.payload }}'}}}"
	}
	sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflows/main.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {payload: {type: string, default: x}}}}\n" + job)}}}
	if call {
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: "workflows/child.yml", Mode: 0644, Data: []byte("on: {workflow_call: {inputs: {payload: {type: string, required: true}}}}\njobs: {work: {steps: [{run: echo retained, shell: sh}]}}")}})
	}
	capture, err := CaptureNativePlan(t.Context(), sources)
	if err != nil {
		t.Fatal(err)
	}
	return capture
}

func TestNativeCaptureInputAllowancePrecedesDefaultsAndCalls(t *testing.T) {
	for _, tc := range []struct {
		name   string
		call   bool
		limit  int64
		denied bool
	}{
		{"root-exact", false, 264, false},
		{"root-short", false, 263, true},
		{"call-exact", true, 812, false},
		{"call-short", true, 811, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := nativeInputCaptureFixture(t, tc.call)
			owner := newNativePlanMaterialization(t.Context())
			owner.inputValues.remaining = tc.limit
			plan, inputs, err := capture.inspectWithInputs(t.Context(), "workflows/main.yml", owner)
			if tc.denied && !tc.call {
				if plan != nil || inputs != nil || !errors.Is(err, errNativePlanInputMaterializationLimit) {
					t.Fatal("root default constructed beyond reserved allowance", plan, inputs, err)
				}
				return
			}
			if err != nil || plan == nil || inputs["payload"] != "x" {
				t.Fatal("capture lost resolved root default", plan, inputs, err)
			}
			if tc.denied {
				if len(plan.calls) != 1 || len(plan.Tasks) != 1 || plan.Tasks[0].Reason != "input_materialization_limit" || plan.Tasks[0].Definition != nil {
					t.Fatal("derived call retained before reservation", plan)
				}
			} else {
				wantCalls := 1
				if tc.call {
					wantCalls = 2
				}
				if len(plan.calls) != wantCalls || len(plan.Tasks) != 0 || owner.inputValues.remaining != 0 {
					t.Fatal("exact allowance lost valid source projection", plan, owner.inputValues.remaining)
				}
				if tc.call && plan.calls[1].inputs["payload"] != "x" {
					t.Fatal("retained call identity lost the defaulted argument", plan.calls)
				}
			}
		})
	}
}

func TestNativeCaptureInputProjectionKeepsDefaultsAndCancellation(t *testing.T) {
	for _, name := range []string{"defaults", "canceled"} {
		t.Run(name, func(t *testing.T) {
			capture := nativeInputCaptureFixture(t, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if name == "canceled" {
				cancel()
			}
			runner := &planProjectionRunner{}
			verifier, err := capture.PrepareSnapshotVerification(ctx, "workflows/main.yml", "0123456789abcdef0123456789abcdef", true, runner.controls())
			if name == "canceled" {
				if verifier != nil || err == nil || len(runner.calls) != 0 || runner.preflights != 0 {
					t.Fatal("canceled capture reached projection controls", verifier, err, runner)
				}
				return
			}
			if err != nil || verifier == nil || len(verifier.plan.calls) != 2 || len(verifier.plan.calls[0].inputs) != 0 || verifier.plan.calls[1].inputs["payload"] != "x" {
				t.Fatal("snapshot projection changed supplied/default call identity", verifier, err)
			}
			if len(runner.calls) != 0 || runner.preflights != 0 || runner.secretReads != 0 {
				t.Fatal("pure projection crossed an execution boundary", runner)
			}
		})
	}
}
