package workflows_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const cfSourceRequestSHA = "9f33fabac12145690bd45eb28f7e9f0d3bcdc2270861e14be9daaac023c400d1"
const cfSourceWrapperSHA = "997361c88b6fda7e7beab98f722e6831593686df4907e1d4172712fb4570a56b"

func TestAuthenticatedRetainedSourceCFConsumer(t *testing.T) {
	requestPath, wrapper := os.Getenv("AW_CF_SOURCE_REQUEST"), os.Getenv("AW_CF_SOURCE_WRAPPER")
	if requestPath == "" || wrapper == "" {
		t.Skip("component requires the separately pinned CF source request and Python consumer fixture")
	}
	metadata := buildinfo.Metadata()
	if metadata["commit"] == "development" || metadata["dirty"] != "false" || metadata["source_fingerprint"] == "unrecorded" {
		t.Fatal("component requires truthful recorded clean engine source metadata")
	}
	requestSHA := declaredSourceFixtureSHA(t, "AW_CF_SOURCE_REQUEST_SHA", cfSourceRequestSHA)
	wrapperSHA := declaredSourceFixtureSHA(t, "AW_CF_SOURCE_WRAPPER_SHA", cfSourceWrapperSHA)
	raw := pinnedSourceFixture(t, requestPath, requestSHA)
	_ = pinnedSourceFixture(t, wrapper, wrapperSHA)
	for _, mode := range []string{"source", "controlled"} {
		t.Run(mode, func(t *testing.T) {
			var request clirunner.PlanAdmissionRequest
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			if err := decoder.Decode(&request); err != nil {
				t.Fatal(err)
			}
			// The staged CF package keeps every original byte and workspace-relative
			// workflow reference. A
			// fixed caller invokes only its original shared helper; no public main,
			// native turn, provider or arbitrary command is executed by this fixture.
			const prefix = ""
			const caller = "workflows/source-consumer-fixture.yml"
			for i := range request.Sources {
				request.Sources[i].Input.Path = prefix + request.Sources[i].Input.Path
			}
			request.Config = prefix + request.Config
			request.Workflow = caller
			request.Workspace = t.TempDir()
			for i := range request.Skills {
				request.Skills[i].Prefix = prefix + request.Skills[i].Prefix
			}
			component, ok := request.Inputs["component"].(map[string]any)
			if !ok {
				t.Fatal("immutable request has no original component packet")
			}
			originalInputs, ok := component["call"].(map[string]any)
			if !ok {
				t.Fatal("immutable request has no original full native inputs")
			}
			workflow := workflows.Workflow{On: workflows.WorkflowTriggers{WorkflowCall: &workflows.WorkflowCall{Inputs: map[string]workflows.Input{"component": {Type: "object", Required: true}}, Secrets: map[string]workflows.Secret{"github_token": {Required: true}}}}, Jobs: map[string]workflows.Job{"consumer": {Uses: prefix + "workflows/helper.yml", With: map[string]any{"operation": "claim", "payload": map[string]any{"component": "${{ inputs.component }}"}}, Secrets: "inherit"}, "source_scope": {If: "false", Uses: prefix + "workflows/native.yml", With: originalInputs, Secrets: "inherit"}}}
			data, err := yaml.Marshal(workflow)
			if err != nil {
				t.Fatal(err)
			}
			request.Sources = append(request.Sources, workflows.NativePlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: caller, Mode: 0644, Data: data}})
			capture, err := workflows.CaptureNativePlan(t.Context(), request.Sources)
			if err != nil {
				t.Fatal(err)
			}
			manifest := capture.SourceManifest()
			paths := make([]string, len(manifest.Entries))
			for i, entry := range manifest.Entries {
				paths[i] = entry.Path
			}
			provenance := workflows.DispatchProvenance{Version: 1, RequestID: "retained-source-fixture-" + mode, Purpose: "workflow", RequestDigest: requestSHA, WorkspaceDigest: fixtureSHA([]byte(request.Workspace)), SourceDigest: manifest.ID, HostDigest: metadata["source_fingerprint"], Skill: "dk-pr-fix", NativeRole: request.NativeRole}
			request.Envelope.BoundaryIdentity = "authenticated-source-consumer-fixture-v1"
			request.Envelope.RequestID = provenance.RequestID
			request.Envelope.Package = &workflows.NativePlanPackage{Binding: workflows.PackageBinding{Version: 1, Name: "cf-workflows", PackageVersion: "fixture-source-component", EngineVersion: "fixture-recorded-engine", Skill: "dk-pr-fix", Workflow: caller, Digest: manifest.ID, Dispatch: &provenance}, Paths: paths}
			plan := clirunner.InspectPlan(t.Context(), request)
			if !plan.Bound || plan.Identity == "" {
				t.Fatal("fixed caller did not bind", plan.Diagnostics)
			}
			bound, err := clirunner.BindNativePlan(t.Context(), request, plan.Identity)
			if err != nil {
				t.Fatal(err)
			}
			runner, err := clirunner.NativePlanRunner(t.Context(), bound)
			if err != nil {
				t.Fatal(err)
			}
			fixture := workflows.RunAuthenticatedSourceConsumerFixture(t, bound, &sourceConsumerConfiguredRunner{runner}, runner.Config.CommandExecutionPolicy(), wrapper, mode)
			_ = pinnedSourceFixture(t, requestPath, requestSHA)
			_ = pinnedSourceFixture(t, wrapper, wrapperSHA)
			summary := fixture.Summary
			if fixture.CurrentRun == nil || fixture.CurrentRun.NativePlanIdentity != bound.ExpectedIdentity || fixture.CurrentRun.OriginalAction.Workflow != prefix+"workflows/helper.yml" || fixture.CallerDeadline == nil || fixture.CallerDeadline.Scope.RuntimeOwner != fixture.CurrentRun.RuntimeOwner {
				t.Fatal("consumer did not retain its actual original root/fence/deadline", fixture)
			}
			var result map[string]any
			if json.Unmarshal(summary, &result) != nil || result["execution_authority"] != "none" {
				t.Fatal("consumer did not retain read-only evidence", string(summary))
			}
			if mode == "source" && result["kind"] != "cf-retained-source-component-fixture-v1" || mode == "controlled" && (result["kind"] != "cf-retained-controlled-component-fixture-v1" || result["model"] != "gpt-5.4-mini" || result["effort"] != "low" || result["turns"] != float64(8) || result["skill_status"] != "none") {
				t.Fatal("consumer source/configured controls differ", string(summary))
			}
			t.Logf("recorded engine %s source %s; original fixed-caller identity %s; consumer %s", metadata["commit"], metadata["source_fingerprint"], bound.ExpectedIdentity, summary)
			if evidence := os.Getenv("AW_CF_SOURCE_EVIDENCE"); evidence != "" {
				if err := os.MkdirAll(evidence, 0700); err != nil {
					t.Fatal(err)
				}
				record, _ := json.MarshalIndent(map[string]any{"engine": metadata, "native_plan_identity": bound.ExpectedIdentity, "request_sha256": requestSHA, "wrapper_sha256": wrapperSHA, "consumer": result, "current_run": fixture.CurrentRun, "caller_deadline": fixture.CallerDeadline, "execution_authority": "none", "provider_calls": 0, "actual_container": false}, "", "  ")
				if err := os.WriteFile(filepath.Join(evidence, path.Base(mode)+".json"), append(record, '\n'), 0600); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Source-only inspection does not require installed provider executables. Keep
// every actual admission/verification/role restoration method, suppress only
// provider availability probing and reject any attempted provider dispatch.
type sourceConsumerConfiguredRunner struct{ *clirunner.Runner }

func (r *sourceConsumerConfiguredRunner) RunnerForRoles(raw json.RawMessage) (workflows.AgentRunner, error) {
	actual, err := r.Runner.RunnerForRoles(raw)
	if err != nil {
		return nil, err
	}
	return &sourceConsumerConfiguredRunner{actual.(*clirunner.Runner)}, nil
}
func (*sourceConsumerConfiguredRunner) Preflight(ctx context.Context, _ []string) error {
	return ctx.Err()
}
func (*sourceConsumerConfiguredRunner) RunAgent(context.Context, workflows.AgentRequest) (map[string]any, error) {
	return nil, fmt.Errorf("source consumer fixture refuses provider execution")
}

func pinnedSourceFixture(t *testing.T, name, expected string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil || fixtureSHA(data) != expected {
		t.Fatalf("immutable source fixture changed: %s %v", name, err)
	}
	return data
}

func declaredSourceFixtureSHA(t *testing.T, name, fallback string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != sha256.Size || hex.EncodeToString(decoded) != value {
		t.Fatal("external component fixture requires an exact lowercase SHA256", name)
	}
	return value
}
func fixtureSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
