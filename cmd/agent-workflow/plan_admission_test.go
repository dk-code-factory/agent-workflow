package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func planCLIRequest() clirunner.PlanAdmissionRequest {
	request := clirunner.PlanAdmissionRequest{SchemaVersion: 1, Config: "agents.yml", Workflow: "workflows/main.yml", Workspace: "/captured-workspace", WorkspaceClassification: "nonsecret"}
	for name, data := range map[string]string{
		"agents.yml":              "agent-runtime: reader\nagents:\n  reader:\n    provider: claude-sdk\n    bridge: bridge/bridge.mjs\n    model: review-model\n    tools: [Read, Bash]\n    authentication: {mode: native, credential-env: CLI_PLAN_TOKEN}\n",
		"workflows/main.yml":      "jobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review}}]}}\n",
		"workflows/reviewer.yaml": "name: reviewer\ndescription: Review\ninstructions: Inspect captured material\ntool-policy: read-only\n",
		"bridge/bridge.mjs":       "// captured bytes; never executed\n",
		"bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json": `{"version":"0.3.332"}`,
	} {
		request.Sources = append(request.Sources, clirunner.PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: name, Mode: 0644, Data: []byte(data)}})
	}
	return request
}

func planCLIJSON(t *testing.T, request clirunner.PlanAdmissionRequest) []byte {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func planCLIReport(t *testing.T, out *bytes.Buffer) clirunner.PlanAdmissionReport {
	t.Helper()
	decoder := json.NewDecoder(out)
	var report clirunner.PlanAdmissionReport
	if err := decoder.Decode(&report); err != nil {
		t.Fatal("missing JSON report", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		t.Fatal("report stdout contains additional output", err)
	}
	return report
}

func planCLIRecordedEngine() bool {
	build := buildinfo.Metadata()
	return build["dirty"] == "false" && len(build["commit"]) == 40 && strings.Trim(build["commit"], "0123456789abcdef") == "" && len(build["source_fingerprint"]) == 64 && strings.Trim(build["source_fingerprint"], "0123456789abcdef") == ""
}

// Root must run this positive with the actual reviewed clean source commit and
// fingerprint injected by the controlled test build. No request/test setter can
// override engine metadata. A skip is not positive admission evidence.
func TestPlanAdmissionCLIRecordedEnginePositive(t *testing.T) {
	if !planCLIRecordedEngine() {
		t.Skip("requires a test build carrying actual reviewed clean source metadata")
	}
	var out bytes.Buffer
	if err := planAdmissionCommand(t.Context(), []string{"--request", "-"}, bytes.NewReader(planCLIJSON(t, planCLIRequest())), &out); err != nil {
		t.Fatal("public CLI did not admit captured plan", err, out.String())
	}
	report := planCLIReport(t, &out)
	if !report.Admitted || len(report.Identity) != 64 || report.Build["commit"] != buildinfo.Metadata()["commit"] || report.EngineIdentity != "verified_from_build_metadata" || len(report.Occurrences) != 1 || len(report.Sources) != 5 {
		t.Fatal("public engine evidence missing", report)
	}
	occurrence := report.Occurrences[0]
	if occurrence.Status != "admitted" || occurrence.Role != "reader" || occurrence.Model != "review-model" || occurrence.Coordinate != "workflows/main.yml/jobs/review/steps/1" || !reflect.DeepEqual(occurrence.NativeTools, []string{"Read"}) || len(occurrence.BrokerGrants) != 0 || occurrence.Skill != "none" {
		t.Fatal("CLI lost exact selected native controls", occurrence)
	}
	if report.ExecutionAuthority != "none" || report.LocalRuntime != "not_checked" || report.LiveConformance != "not_checked" {
		t.Fatal("report acquired execution/provider authority", report)
	}
}

func TestPlanAdmissionCLIUnrecordedOrDirtyEngineIsUnadmitted(t *testing.T) {
	if planCLIRecordedEngine() {
		t.Skip("requires a default, unknown or dirty engine test build")
	}
	var out bytes.Buffer
	err := planAdmissionCommand(t.Context(), []string{"--request", "-"}, bytes.NewReader(planCLIJSON(t, planCLIRequest())), &out)
	report := planCLIReport(t, &out)
	if !errors.Is(err, errPlanUnadmitted) || report.Admitted || report.Identity != "" || report.EngineIdentity != "unverified" {
		t.Fatal("unrecorded/dirty engine obtained a binding", err, report)
	}
	for _, role := range report.Roles {
		if role.Identity != "" {
			t.Fatal("unverified engine retained role identity", role)
		}
	}
}

func TestPlanAdmissionCLIFileDispatchAndStdinAgree(t *testing.T) {
	t.Setenv("PATH", "")
	t.Chdir(t.TempDir())
	raw := planCLIJSON(t, planCLIRequest())
	path := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	var fileOut, stdinOut, stderr bytes.Buffer
	fileErr := command(t.Context(), []string{"plan-admission", "--request", path}, &fileOut, &stderr)
	stdinErr := planAdmissionCommand(t.Context(), []string{"--request", "-"}, bytes.NewReader(raw), &stdinOut)
	if !errors.Is(fileErr, stdinErr) || !reflect.DeepEqual(planCLIReport(t, &fileOut), planCLIReport(t, &stdinOut)) || stderr.Len() != 0 {
		t.Fatal("file and stdin dispatch differ", fileErr, stdinErr, stderr.String())
	}
	for _, name := range []string{"agents.yml", ".agent-workflow"} {
		if _, err := os.Lstat(name); !os.IsNotExist(err) {
			t.Fatal("early command initialized workspace", name, err)
		}
	}
}

func TestPlanAdmissionCLIRejectsStrictWireViolationsWithoutEchoes(t *testing.T) {
	for name, raw := range map[string]string{
		"invalid-utf8":       "{\"inputs\":{\"subject\":\"\xff\"}}",
		"unknown":            `{"SECRET_CANARY":true}`,
		"case-alias":         `{"schema_version":1,"SCHEMA_VERSION":1}`,
		"nested-unknown":     `{"sources":[{"classification":"nonsecret","input":{"Path":"secret","Mode":420,"Data":"","SECRET_CANARY":true}}]}`,
		"nested-wrong-case":  `{"sources":[{"input":{"path":"SECRET_CANARY"}}]}`,
		"skill-unknown":      `{"skills":[{"input":"selected","SECRET_CANARY":"value"}]}`,
		"duplicate":          `{"schema_version":1,"schema_version":1}`,
		"nested-duplicate":   `{"inputs":{"role":"SECRET_CANARY","\u0072ole":"other"}}`,
		"trailing":           `{"schema_version":1} {"SECRET_CANARY":true}`,
		"garbage":            `{"schema_version":1} SECRET_CANARY`,
		"malformed":          `{"schema_version":1,"SECRET_CANARY":`,
		"wrong-type":         `{"schema_version":"SECRET_CANARY"}`,
		"byte-array":         `{"sources":[{"input":{"Data":[65]}}]}`,
		"bad-base64":         `{"sources":[{"input":{"Data":"SECRET_CANARY"}}]}`,
		"null":               `null`,
		"array":              `[]`,
		"report-attestation": `{"admitted":true,"identity":"SECRET_CANARY"}`,
		"build-override":     `{"build":{"commit":"SECRET_CANARY"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			err := planAdmissionCommand(t.Context(), []string{"--request", "-"}, strings.NewReader(raw), &out)
			encoded := out.String()
			report := planCLIReport(t, &out)
			if !errors.Is(err, errPlanRequestRejected) || report.Admitted || report.Identity != "" || report.ConfigDigest != "" || len(report.Sources) != 0 || len(report.Diagnostics) != 1 || strings.Contains(encoded+fmt.Sprint(err), "SECRET_CANARY") {
				t.Fatal("strict wire rejection leaked data or produced binding", name, err, encoded)
			}
		})
	}
}

func TestPlanAdmissionCLIUsesPublicSchemaAndSourceDenials(t *testing.T) {
	for _, variant := range []string{"schema", "secret", "malformed-config", "missing-sdk"} {
		t.Run(variant, func(t *testing.T) {
			request := planCLIRequest()
			want := ""
			switch variant {
			case "schema":
				request.SchemaVersion = 2
				want = "unsupported_schema"
			case "secret":
				request.Sources[0].Classification = "secret"
				want = "source_identity_unverified"
			case "malformed-config":
				for i := range request.Sources {
					if request.Sources[i].Input.Path == request.Config {
						request.Sources[i].Input.Data = []byte("UNKNOWN_CONFIG_FIELD: SECRET_CANARY\n")
					}
				}
				want = "invalid_config"
			case "missing-sdk":
				for i := range request.Sources {
					if strings.HasSuffix(request.Sources[i].Input.Path, "package.json") {
						request.Sources[i].Input.Data = []byte("{}")
					}
				}
			}
			var out bytes.Buffer
			err := planAdmissionCommand(t.Context(), []string{"--request", "-"}, bytes.NewReader(planCLIJSON(t, request)), &out)
			encoded := out.String()
			report := planCLIReport(t, &out)
			if variant == "missing-sdk" {
				actual := clirunner.InspectPlan(t.Context(), request)
				if report.Admitted != actual.Admitted || report.Identity != actual.Identity || actual.Admitted && err != nil || !actual.Admitted && !errors.Is(err, errPlanUnadmitted) || strings.Contains(encoded, "SECRET_CANARY") {
					t.Fatal("transport changed actual structural admission", err, report, actual)
				}
				if report.ExecutionAuthority != "none" || report.LocalRuntime != "not_checked" || report.LiveConformance != "not_checked" {
					t.Fatal("transport verified runtime availability", report)
				}
				for _, role := range report.Roles {
					if role.Prerequisites != "unverified" {
						t.Fatal("transport metadata verified prerequisites", role)
					}
				}
				return
			}
			if !errors.Is(err, errPlanUnadmitted) || report.Admitted || report.Identity != "" || strings.Contains(encoded, "SECRET_CANARY") {
				t.Fatal("library denial escaped public transport", variant, err, encoded)
			}
			if want != "" && !reflect.DeepEqual(report.Diagnostics, []string{want}) {
				t.Fatal("transport replaced public schema/source diagnostic", variant, report)
			}
		})
	}
}

func TestPlanAdmissionCLIFlagsReadFailuresAndHelpAreSanitized(t *testing.T) {
	for _, args := range [][]string{nil, {"--unknown-SECRET_CANARY"}, {"--request"}, {"--request", ""}, {"--request", "SECRET_CANARY", "positional"}, {"--request", "-", "--request", "SECRET_CANARY"}, {"--request", filepath.Join(t.TempDir(), "SECRET_CANARY")}} {
		var out bytes.Buffer
		err := planAdmissionCommand(t.Context(), args, strings.NewReader("{}"), &out)
		encoded := out.String()
		report := planCLIReport(t, &out)
		if !errors.Is(err, errPlanRequestRejected) || report.Admitted || strings.Contains(encoded+fmt.Sprint(err), "SECRET_CANARY") {
			t.Fatal("flag/file error leaked supplied data", args, err, encoded)
		}
	}
	var help bytes.Buffer
	if err := planAdmissionCommand(t.Context(), []string{"--help"}, nil, &help); err != nil || !strings.Contains(help.String(), "--request FILE|-") {
		t.Fatal("missing safe help", err, help.String())
	}
}

type planCLIRepeatedReader struct{ remaining int }

func (reader *planCLIRepeatedReader) Read(data []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.EOF
	}
	if len(data) > reader.remaining {
		data = data[:reader.remaining]
	}
	for i := range data {
		data[i] = ' '
	}
	reader.remaining -= len(data)
	return len(data), nil
}

func TestPlanAdmissionCLITransportBoundsAndExactNumbers(t *testing.T) {
	if _, code := readPlanAdmissionRequest(t.Context(), &planCLIRepeatedReader{maxPlanRequestBytes + 1}); code != "request_limit" {
		t.Fatal("wire byte bound not enforced", code)
	}
	for name, raw := range map[string]string{
		"depth":  `{"inputs":{"nested":` + strings.Repeat("[", maxPlanJSONDepth+1) + `null` + strings.Repeat("]", maxPlanJSONDepth+1) + `}}`,
		"tokens": `{"inputs":{"items":[` + strings.Repeat("0,", maxPlanJSONTokens) + `0]}}`,
	} {
		if _, code := readPlanAdmissionRequest(t.Context(), strings.NewReader(raw)); code != "request_limit" {
			t.Fatal("wire complexity bound not enforced", name, code)
		}
	}
	request, code := readPlanAdmissionRequest(t.Context(), strings.NewReader(`{"schema_version":1,"inputs":{"large":9007199254740993,"decimal":1e400,"Role":true,"role":false}}`))
	if code != "" || request.Inputs["large"] != json.Number("9007199254740993") || request.Inputs["decimal"] != json.Number("1e400") || request.Inputs["Role"] != true || request.Inputs["role"] != false {
		t.Fatal("typed JSON decoding changed numeric/input semantics", request, code)
	}
}

type planCLIReadTrap struct {
	reads   int
	failure error
}

func (reader *planCLIReadTrap) Read([]byte) (int, error) { reader.reads++; return 0, reader.failure }

type planCLIWriteTrap struct{}

func (planCLIWriteTrap) Write([]byte) (int, error) { return 0, errors.New("OUTPUT_SECRET_CANARY") }

func TestPlanAdmissionCLICancellationAndIOErrorsDoNotLeak(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reader := &planCLIReadTrap{failure: errors.New("READ_SECRET_CANARY")}
	var out bytes.Buffer
	if err := planAdmissionCommand(ctx, []string{"--request", "-"}, reader, &out); !errors.Is(err, context.Canceled) || reader.reads != 0 {
		t.Fatal("canceled request read input", err, reader.reads)
	}
	if report := planCLIReport(t, &out); !reflect.DeepEqual(report.Diagnostics, []string{"canceled"}) {
		t.Fatal("cancellation lost fixed diagnostic", report)
	}
	out.Reset()
	err := planAdmissionCommand(t.Context(), []string{"--request", "-"}, reader, &out)
	if !errors.Is(err, errPlanRequestRejected) || strings.Contains(out.String()+fmt.Sprint(err), "READ_SECRET_CANARY") {
		t.Fatal("input error leaked", err, out.String())
	}
	if err := planAdmissionCommand(t.Context(), []string{"--request", "-"}, strings.NewReader("{}"), planCLIWriteTrap{}); !errors.Is(err, errPlanOutput) || strings.Contains(err.Error(), "OUTPUT_SECRET_CANARY") {
		t.Fatal("output error leaked", err)
	}
}

func TestPlanAdmissionCLICancellationUnblocksStdinAndJoinsCleanup(t *testing.T) {
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var out bytes.Buffer
	var commandErr error
	t.Cleanup(func() { cancel(); _ = input.Close(); _ = writer.Close(); <-done })
	go func() {
		defer close(done)
		commandErr = planAdmissionCommand(ctx, []string{"--request", "-"}, input, &out)
	}()
	// Bound the readiness write too: a regression that never reads must reach
	// failure cleanup, which closes both owned descriptors and joins the command.
	if err := writer.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Exceed a pipe buffer to ensure reading has started without an elapsed-time
	// readiness assertion. Keep the writer open so EOF cannot complete the read.
	if _, err := writer.Write(bytes.Repeat([]byte(" "), 1<<20)); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
		if !errors.Is(commandErr, context.Canceled) {
			t.Fatal("canceled stdin produced another outcome", commandErr)
		}
		if report := planCLIReport(t, &out); !reflect.DeepEqual(report.Diagnostics, []string{"canceled"}) {
			t.Fatal("blocked stdin lost cancellation diagnostic", report)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled request stayed blocked on stdin")
	}
}

func TestPlanAdmissionCLIHasNoConfiguredProcessProviderOrStateEffects(t *testing.T) {
	planAdmissionCLIHasNoConfiguredProcessProviderOrStateEffects(t)
}

func TestPlanAdmissionCLIRecordedEngineHasNoConfiguredProcessProviderOrStateEffects(t *testing.T) {
	if !planCLIRecordedEngine() {
		t.Skip("requires a test build carrying actual reviewed clean source metadata")
	}
	planAdmissionCLIHasNoConfiguredProcessProviderOrStateEffects(t)
}

func planAdmissionCLIHasNoConfiguredProcessProviderOrStateEffects(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("PATH", "")
	t.Setenv("CLI_PLAN_TOKEN", "ENV_SECRET_CANARY")
	marker := filepath.Join(root, "started")
	commandPath := filepath.Join(root, "configured-command")
	// Shell builtins keep the marker observable with the deliberately empty
	// PATH, even if a caller ignores a mistakenly invoked hook's result.
	quotedMarker := "'" + strings.ReplaceAll(marker, "'", "'\\''") + "'"
	if err := os.WriteFile(commandPath, []byte("#!/bin/sh\nprintf '%s' started > "+quotedMarker+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	probeCtx, probeCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer probeCancel()
	probe := exec.CommandContext(probeCtx, commandPath)
	probe.WaitDelay = time.Second
	if output, err := probe.CombinedOutput(); err != nil {
		t.Fatal("configured-process sentinel cannot observe a launch", err, string(output))
	}
	if probe.ProcessState == nil || !probe.ProcessState.Exited() {
		t.Fatal("configured-process sentinel launch was not joined")
	}
	if observed, err := os.ReadFile(marker); err != nil || string(observed) != "started" {
		t.Fatal("configured-process sentinel did not record the positive launch", err, string(observed))
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatal("configured-process sentinel was not reset", err)
	}
	var calls atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer gateway.Close()
	for _, variant := range []string{"captured", "missing-sdk", "secret"} {
		request := planCLIRequest()
		request.Workspace = filepath.Join(root, "absent-workspace")
		for i := range request.Sources {
			if request.Sources[i].Input.Path == "agents.yml" {
				data := strings.Replace(string(request.Sources[i].Input.Data), "provider: claude-sdk", "provider: claude-sdk\n    command: "+commandPath, 1)
				request.Sources[i].Input.Data = []byte(strings.Replace(data, "mode: native", "mode: gateway, endpoint: '"+gateway.URL+"'", 1))
			}
			if variant == "missing-sdk" && strings.HasSuffix(request.Sources[i].Input.Path, "package.json") {
				request.Sources[i].Input.Data = []byte("{}")
			}
			if variant == "secret" && request.Sources[i].Input.Path == request.Workflow {
				request.Sources[i].Classification = "secret"
			}
		}
		path := filepath.Join(root, "request.json")
		if err := os.WriteFile(path, planCLIJSON(t, request), 0600); err != nil {
			t.Fatal(err)
		}
		var out, stderr bytes.Buffer
		err := command(t.Context(), []string{"plan-admission", "--request", path}, &out, &stderr)
		encoded := out.String()
		report := planCLIReport(t, &out)
		// Missing runtime SDK metadata does not change structural support. The
		// recorded wrapper exercises both supported variants and secret refusal.
		wantAdmitted := variant != "secret" && planCLIRecordedEngine()
		if report.Admitted != wantAdmitted || (err == nil) != wantAdmitted || !wantAdmitted && !errors.Is(err, errPlanUnadmitted) || calls.Load() != 0 || strings.Contains(encoded+stderr.String(), "ENV_SECRET_CANARY") {
			t.Fatal("report used runtime/provider/credential authority", variant, err, encoded, calls.Load())
		}
		for _, name := range []string{marker, ".agent-workflow", request.Workspace, "agents.yml"} {
			if _, err := os.Lstat(name); !os.IsNotExist(err) {
				t.Fatal("inspection created command/state/source output", name, err)
			}
		}
	}
}
