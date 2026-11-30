package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativePlanExecutionTransportRejectsInvalidInputsBeforeStateEffects(t *testing.T) {
	for _, variant := range []string{"missing-identity", "malformed-identity", "duplicate-identity", "invalid-request", "report-as-request", "invalid-run-id", "duplicate-state"} {
		t.Run(variant, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "not-created")
			identity := strings.Repeat("a", 64)
			verb := "run-plan"
			request := `{}`
			args := []string{"--request", "-", "--identity", identity, "--state", state}
			switch variant {
			case "missing-identity":
				args = []string{"--request", "-", "--state", state}
			case "malformed-identity":
				args = []string{"--request", "-", "--identity", "PRIVATE_CANARY", "--state", state}
			case "duplicate-identity":
				args = append(args, "--identity", identity)
			case "invalid-request":
				request = `{"schema_version":1,"unexpected":"PRIVATE_CANARY"}`
			case "report-as-request":
				request = `{"schema_version":1,"admitted":true,"identity":"` + identity + `","execution_authority":"none"}`
			case "invalid-run-id":
				verb = "resume-plan"
				args = []string{"--identity", identity, "--state", state, "PRIVATE_CANARY"}
			case "duplicate-state":
				args = append(args, "--state", state)
			}
			var out, diagnostics bytes.Buffer
			err := executeNativePlanCLI(t.Context(), verb, args, strings.NewReader(request), &out, &diagnostics)
			if err == nil || strings.Contains(err.Error(), "PRIVATE_CANARY") || out.Len() != 0 {
				t.Fatal("invalid comparison transport accepted or echoed", err, out.String())
			}
			if _, statErr := os.Stat(state); !os.IsNotExist(statErr) {
				t.Fatal("invalid request touched state", statErr)
			}
		})
	}
}

func TestNativePlanExecutionTransportHelpHasNoStateEffects(t *testing.T) {
	var out, diagnostics bytes.Buffer
	if err := executeNativePlanCLI(t.Context(), "run-plan", []string{"--help"}, nil, &out, &diagnostics); err != nil || !strings.Contains(out.String(), "--identity SHA256") {
		t.Fatal(err, out.String())
	}
}
