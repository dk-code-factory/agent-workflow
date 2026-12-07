package clirunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func TestPlanVerificationPrivateCanonicalRecord(t *testing.T) {
	// Codec-only data, never an actual capture or successful engine assertion.
	record := planVerificationRecord{Version: 1, Policy: planPolicyRevision, PlanSHA256: strings.Repeat("a", 64), SourceSHA256: strings.Repeat("b", 64), Build: buildinfo.Metadata(), Config: "agents.yml", Workflow: "workflows/main.yml"}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := decodePlanVerificationRecord(raw)
	if err != nil || !reflect.DeepEqual(parsed, record) {
		t.Fatal("private canonical codec changed", parsed, err)
	}
	for _, variant := range []string{"unknown", "duplicate", "nested-duplicate", "alias", "missing", "version", "policy", "plan", "source", "config", "workflow", "null-build", "malformed", "trailing", "whitespace", "null", "oversize", "utf8"} {
		t.Run(variant, func(t *testing.T) {
			changed := bytes.Clone(raw)
			switch variant {
			case "unknown":
				changed = append([]byte(`{"PRIVATE_CANARY":true,`), raw[1:]...)
			case "duplicate":
				changed = append([]byte(`{"version":1,`), raw[1:]...)
			case "nested-duplicate":
				changed = bytes.Replace(raw, []byte(`"build":{`), []byte(`"build":{"commit":"PRIVATE_CANARY",`), 1)
			case "alias":
				changed = bytes.Replace(raw, []byte(`"config":`), []byte(`"CONFIG":`), 1)
			case "missing":
				changed = bytes.Replace(raw, []byte(`"version":1,`), nil, 1)
			case "version":
				changed = bytes.Replace(raw, []byte(`"version":1`), []byte(`"version":2`), 1)
			case "policy":
				changed = bytes.Replace(raw, []byte(planPolicyRevision), []byte("PRIVATE_CANARY"), 1)
			case "plan":
				changed = bytes.Replace(raw, []byte(strings.Repeat("a", 64)), []byte("PRIVATE_CANARY"), 1)
			case "source":
				changed = bytes.Replace(raw, []byte(strings.Repeat("b", 64)), []byte("PRIVATE_CANARY"), 1)
			case "config":
				changed = bytes.Replace(raw, []byte("agents.yml"), []byte("../PRIVATE_CANARY"), 1)
			case "workflow":
				changed = bytes.Replace(raw, []byte("workflows/main.yml"), []byte("./workflows/main.yml"), 1)
			case "null-build":
				copy := record
				copy.Build = nil
				changed, _ = json.Marshal(copy)
			case "malformed":
				changed = raw[:len(raw)-1]
			case "trailing":
				changed = append(changed, []byte(`{}`)...)
			case "whitespace":
				changed = append(changed, '\n')
			case "null":
				changed = []byte("null")
			case "oversize":
				changed = []byte(strings.Repeat(" ", maxPlanVerificationRecordBytes+1))
			case "utf8":
				changed = []byte{0xff}
			}
			if _, err := decodePlanVerificationRecord(changed); err == nil || err.Error() != "invalid_native_plan_verification" {
				t.Fatal("noncanonical record accepted or leaked", err)
			}
		})
	}
}

func planRoleDerivationFixture(t *testing.T) (*capturedPlan, Config, json.RawMessage) {
	t.Helper()
	request := nativePlanFixture()
	request.Workspace = t.TempDir()
	replacePlanSource(&request, request.Config, func(s string) string {
		return "execution: {mode: local}\ncontroller: {temporary-directory: scratch}\nmcp-servers:\n  unused:\n    transport: stdio\n    command: /PRIVATE_CANARY/never-run\n    environment-env: {TOKEN: UNUSED_CREDENTIAL_REFERENCE}\n" + s
	})
	for _, source := range request.Sources {
		name := filepath.Join(request.Workspace, source.Input.Path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, source.Input.Data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	ordinary, err := LoadConfig(filepath.Join(request.Workspace, request.Config))
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := (&Runner{Config: ordinary, Workspace: request.Workspace}).PinRoles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(pinned, &ordinary); err != nil {
		t.Fatal(err)
	}
	roles, err := (&Runner{Config: ordinary, Workspace: request.Workspace}).DiscoverRoles(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(roles, &ordinary); err != nil {
		t.Fatal(err)
	}
	sources, err := workflows.CaptureNativePlan(t.Context(), request.Sources, workflows.NativePlanSelection{Workspace: request.Workspace})
	if err != nil {
		t.Fatal(err)
	}
	// Source/config projection only; this value has no engine admission identity.
	capture := &capturedPlan{request: request, sources: sources}
	if err := os.RemoveAll(request.Workspace); err != nil {
		t.Fatal(err)
	}
	return capture, ordinary, roles
}

func TestPlanRoleProjectionAgreesWithActualOrdinaryDerivation(t *testing.T) {
	capture, ordinary, roles := planRoleDerivationFixture(t)
	t.Setenv("PATH", "")
	t.Setenv("TOKEN_REFERENCE", "PROJECTION_SECRET_CANARY")
	t.Setenv("UNUSED_CREDENTIAL_REFERENCE", "PROJECTION_SECRET_CANARY")
	cfg, err := capture.projectedRoleConfig()
	if err != nil || !reflect.DeepEqual(cfg, ordinary) {
		t.Fatal("captured role projection differs from ordinary pin/discovery", cfg, ordinary, err)
	}
	// discoverMCP returns an allocated empty granted catalog even when no
	// connector is eligible; projection must retain that exact [] identity.
	emptyHash := sha256.Sum256([]byte("[]"))
	if cfg.ToolCatalog == nil || len(cfg.ToolCatalog) != 0 || cfg.CatalogFingerprint != hex.EncodeToString(emptyHash[:]) || cfg.MCPServers["unused"].Command != "/PRIVATE_CANARY/never-run" || cfg.Agents["writer"].Model != "writer-model" {
		t.Fatal("empty granted catalog, unused server or sibling isolation changed", cfg)
	}
	runner := &Runner{Config: cfg, Workspace: capture.request.Workspace}
	if err := runner.verifyPlanRoleSnapshot(capture, roles, cfg.CommandExecutionPolicy()); err != nil {
		t.Fatal(err)
	}
	cfg.Agents["reader"].Tools[0] = "Write"
	capture.request.Sources[0].Input.Data[0] = '!'
	view := capture.sources.Record()
	view.Sources[0].Input.Data[0] = '!'
	again, err := capture.projectedRoleConfig()
	if err != nil || !reflect.DeepEqual(again, ordinary) {
		t.Fatal("caller/view mutation changed captured derivation", err)
	}
	if _, err := os.Lstat(capture.request.Workspace); !os.IsNotExist(err) {
		t.Fatal("projection reopened or created original workspace", err)
	}
	// A config-only source value cannot manufacture an actual engine record.
	if raw, err := capture.verificationRecord(t.Context()); err == nil || raw != nil {
		t.Fatal("partial projection asserted engine capture", err)
	}
}

func TestPlanRoleProjectionRejectsCoherentRoleAndExecutionChanges(t *testing.T) {
	for _, variant := range []string{"selector", "profile", "model", "provider", "tools", "grants", "limits", "instructions", "authentication", "workspace", "sibling", "catalog", "fingerprint", "unused-server", "controller", "publication", "global-execution", "role-execution", "command-policy", "raw-roles", "nil-runner", "nil-capture"} {
		t.Run(variant, func(t *testing.T) {
			capture, cfg, roles := planRoleDerivationFixture(t)
			runner := &Runner{Config: cfg, Workspace: capture.request.Workspace}
			role := cfg.Agents["reader"]
			execution := cfg.CommandExecutionPolicy()
			switch variant {
			case "selector":
				cfg.AgentRuntime = "writer"
			case "profile":
				cfg.NativeTaskAdmission++
			case "model":
				role.Model = "foreign-model"
			case "provider":
				role.Provider = "codex-app-server"
			case "tools":
				role.Tools = []string{"Write"}
			case "grants":
				role.MCPGrants = []workflows.ToolGrant{{Server: "engine", Tool: "worker_status"}}
			case "limits":
				role.Limits.MaxTurns++
			case "instructions":
				role.InstructionText += "FOREIGN"
			case "authentication":
				role.Authentication.CredentialEnv = "FOREIGN_REFERENCE"
			case "workspace":
				runner.Workspace = "/foreign"
			case "sibling":
				sibling := cfg.Agents["writer"]
				sibling.Tools = []string{"Read"}
				cfg.Agents["writer"] = sibling
			case "catalog":
				cfg.ToolCatalog = []workflows.ToolDefinition{{Server: "foreign", Name: "tool"}}
			case "fingerprint":
				cfg.CatalogFingerprint = strings.Repeat("0", 64)
			case "unused-server":
				server := cfg.MCPServers["unused"]
				server.Command = "/foreign"
				cfg.MCPServers["unused"] = server
			case "controller":
				cfg.Controller.TempDirectory = "/foreign"
			case "publication":
				cfg.Publication.Repository = "foreign/repository"
			case "global-execution":
				cfg.Execution.Cleanup = "strict"
				execution = cfg.CommandExecutionPolicy()
			case "role-execution":
				role.Execution.Cleanup = "strict"
			case "command-policy":
				execution.Cleanup = "strict"
			case "raw-roles":
				roles = append(bytes.Clone(roles), '\n')
			case "nil-runner":
				runner = nil
			case "nil-capture":
				capture = nil
			}
			cfg.Agents["reader"] = role
			if runner != nil {
				runner.Config = cfg
			}
			if variant != "raw-roles" {
				// A matching stored role envelope cannot attest a changed runner.
				roles, _ = json.Marshal(cfg)
			}
			if err := runner.verifyPlanRoleSnapshot(capture, roles, execution); err == nil || err.Error() != "invalid_native_plan_verification" {
				t.Fatal("coherent foreign role/policy accepted or leaked", err)
			}
		})
	}
}

func TestPlanRoleProjectionRejectsExternalPinsWithoutDiscovery(t *testing.T) {
	for _, variant := range []string{"global-network", "role-network", "container", "grants", "managed"} {
		t.Run(variant, func(t *testing.T) {
			request := nativePlanFixture()
			request.Workspace = filepath.Join(t.TempDir(), "absent")
			replacePlanSource(&request, request.Config, func(s string) string {
				switch variant {
				case "global-network":
					return "execution: {network-runtime: never-resolve}\n" + s
				case "role-network":
					return strings.Replace(s, "provider: claude-sdk", "execution: {network-runtime: never-resolve}\n    provider: claude-sdk", 1)
				case "container":
					return strings.Replace(s, "provider: claude-sdk", "execution: {mode: container, image: never-start}\n    provider: claude-sdk", 1)
				case "grants":
					return strings.Replace(s, "provider: claude-sdk", "mcp-grants: [{server: engine, tool: worker_status}]\n    provider: claude-sdk", 1)
				default:
					return strings.Replace(s, "provider: claude-sdk", "managed-build: {manifest: PRIVATE_CANARY}\n    provider: claude-sdk", 1)
				}
			})
			sources, err := workflows.CaptureNativePlan(t.Context(), request.Sources, workflows.NativePlanSelection{Workspace: request.Workspace})
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", "")
			capture := &capturedPlan{request: request, sources: sources}
			if _, err := capture.projectedRoleConfig(); err == nil || err.Error() != "invalid_native_plan_verification" {
				t.Fatal("external authority projected or error leaked", err)
			}
			if _, err := os.Lstat(request.Workspace); !os.IsNotExist(err) {
				t.Fatal("unsupported projection created workspace", err)
			}
		})
	}
}

func TestPlanVerificationCannotAttestUnknownActualEngine(t *testing.T) {
	if recordedPlanEngine() {
		t.Skip("inverse lane requires the actual uninjected/unknown engine")
	}
	request := nativePlanFixture()
	sources, err := workflows.CaptureNativePlan(t.Context(), request.Sources)
	if err != nil {
		t.Fatal(err)
	}
	record := planVerificationRecord{Version: 1, Policy: planPolicyRevision, PlanSHA256: strings.Repeat("a", 64), SourceSHA256: sources.Record().Identity, Build: buildinfo.Metadata(), Config: request.Config, Workflow: request.Workflow}
	raw, _ := json.Marshal(record)
	if actual, err := restorePlanVerification(t.Context(), sources, raw); err == nil || actual != nil {
		t.Fatal("retained map asserted unknown-engine success", actual, err)
	}
	if actual, err := recapturePlanVerification(t.Context(), sources, request.Config, request.Workflow); err == nil || actual != nil {
		t.Fatal("unknown-engine recapture accepted", actual, err)
	}
}

// Must PASS, not SKIP, in the separately admitted actual reviewed clean-build
// lane. No test setter, synthetic build map or injected-success constructor.
func TestPlanVerificationActualRecordedEngineAndCoherentMutationRefusals(t *testing.T) {
	if !recordedPlanEngine() {
		t.Skip("requires the actual reviewed recorded clean engine")
	}
	request := reusableCatalogPlanFixture()
	request.Workspace = filepath.Join(t.TempDir(), "absent")
	delete(request.Inputs, "subject")
	request.Inputs["count"] = json.Number("9007199254740993")
	replacePlanSource(&request, request.Workflow, func(s string) string {
		return strings.Replace(s, "subject: {type: string}", "subject: {type: string, default: 'Default proposal'}, count: {type: number}", 1)
	})
	t.Setenv("PATH", "")
	t.Setenv("TOKEN_REFERENCE", "RECORD_SECRET_CANARY")
	capture, err := capturePlan(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := capture.verificationRecord(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stored, err := decodePlanVerificationRecord(raw)
	if err != nil || !reflect.DeepEqual(stored.Build, buildinfo.Metadata()) || stored.PlanSHA256 != InspectPlan(t.Context(), request).Identity {
		t.Fatal("actual engine/source record diverged", stored, err)
	}
	request.Sources[0].Input.Data[0] = '!'
	request.Inputs["count"] = "mutated"
	view := capture.sources.Record()
	view.Sources[0].Input.Data[0] = '!'
	actual, err := restorePlanVerification(t.Context(), capture.sources, raw)
	if err != nil || actual.identity != capture.identity {
		t.Fatal("owned source record failed actual-engine round trip", err)
	}
	inputs := actual.sources.Record().Selection.Inputs
	if _, exists := inputs["subject"]; exists || inputs["count"] != json.Number("9007199254740993") {
		t.Fatal("recapture replaced raw inputs with defaults or rounded numbers", inputs)
	}
	// The public inspection handoff exports the complete owning request. The
	// private recapture may retain source bytes only in its opaque capture.
	report := InspectPlan(t.Context(), actual.record().Request)
	if !report.Admitted || report.Occurrences[0].SelectedSkill.ArgumentsDigest != planDigest("Review Default proposal") {
		t.Fatal("reusable parent default did not reach actual selected skill", report)
	}
	for _, variant := range []string{"build", "source-identity", "plan-identity", "config-reference", "workflow-reference", "config-bytes", "definition-bytes", "skill-bytes", "input-number", "nil-source", "canceled", "forged-capture"} {
		t.Run(variant, func(t *testing.T) {
			record, err := decodePlanVerificationRecord(raw)
			if err != nil {
				t.Fatal(err)
			}
			sourceRecord := capture.sources.Record()
			ctx := t.Context()
			switch variant {
			case "build":
				record.Build["commit"] = strings.Repeat("0", 40)
			case "source-identity":
				record.SourceSHA256 = strings.Repeat("0", 64)
			case "plan-identity":
				record.PlanSHA256 = strings.Repeat("0", 64)
			case "config-reference":
				record.Config = "role.md"
			case "workflow-reference":
				record.Workflow = "workflows/missing.yml"
			case "config-bytes", "definition-bytes", "skill-bytes":
				name := map[string]string{"config-bytes": request.Config, "definition-bytes": "workflows/sub/reviewer.yaml", "skill-bytes": "captures/review/note.txt"}[variant]
				for i := range sourceRecord.Sources {
					if sourceRecord.Sources[i].Input.Path == name {
						sourceRecord.Sources[i].Input.Data = append(sourceRecord.Sources[i].Input.Data, '\n')
					}
				}
			case "input-number":
				sourceRecord.Selection.Inputs["count"] = json.Number("9007199254740992")
			case "canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			case "forged-capture":
				forged := *capture
				forged.identity = strings.Repeat("0", 64)
				if data, err := forged.verificationRecord(ctx); err == nil || data != nil {
					t.Fatal("arbitrary private value asserted admission", err)
				}
				return
			}
			sources, err := workflows.CaptureNativePlan(t.Context(), sourceRecord.Sources, sourceRecord.Selection)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(variant, "bytes") || variant == "input-number" {
				// Coherently updated source identity still cannot assert the
				// old plan identity without actual engine reinspection.
				record.SourceSHA256 = sources.Record().Identity
			}
			if variant == "nil-source" {
				sources = nil
			}
			changed, _ := json.Marshal(record)
			actual, err := restorePlanVerification(ctx, sources, changed)
			if variant == "canceled" {
				if actual != nil || !errors.Is(err, context.Canceled) {
					t.Fatal("pure interruption lost its cause", err)
				}
			} else if err == nil || actual != nil || err.Error() != "invalid_native_plan_verification" {
				t.Fatal("changed private protocol accepted or leaked", err)
			}
		})
	}
	if _, err := os.Lstat(request.Workspace); !os.IsNotExist(err) {
		t.Fatal("record verification created workspace", err)
	}
	// A private role/source comparison alone still cannot activate recovery.
	// The actual verifier now exists and independently rejects missing binding.
	verifier, enabled := any(&Runner{}).(workflows.NativePlanVerifier)
	if !enabled || verifier.VerifyNativePlan(t.Context(), nil, nil, workflows.Run{}, workflows.Snapshot{}) == nil {
		t.Fatal("partial inputs acquired execution authority")
	}
}

func TestPlanVerificationPartialFoundationDoesNotImplementRecovery(t *testing.T) {
	verifier, enabled := any(&Runner{}).(workflows.NativePlanVerifier)
	if !enabled || verifier.VerifyNativePlan(t.Context(), nil, nil, workflows.Run{}, workflows.Snapshot{}) == nil {
		t.Fatal("partial inputs bypassed complete snapshot verification")
	}
	if err := (*Runner)(nil).verifyPlanRoleSnapshot(nil, nil, runtimeexec.Policy{}); err == nil {
		t.Fatal("nil partial boundary accepted")
	}
}

func TestNativePlanSharedRoleStampAndCatalogRepresentations(t *testing.T) {
	legacy := Config{Agents: map[string]Agent{"codex": {Provider: "codex-app-server"}}}
	stamped := stampNativePlanRoles(legacy)
	if legacy.AgentRuntime != "" || legacy.NativeTaskAdmission != 0 || stamped.AgentRuntime != "codex" || stamped.NativeTaskAdmission != 1 {
		t.Fatal("fresh default changed legacy input or failed to stamp native role", legacy, stamped)
	}
	managed := Config{AgentRuntime: "codex", Agents: map[string]Agent{"codex": {ManagedBuild: &ManagedBuild{}}}}
	if stampNativePlanRoles(managed).NativeTaskAdmission != 2 {
		t.Fatal("shared derivation lost ordinary managed policy version")
	}
	for _, catalog := range [][]workflows.ToolDefinition{nil, {}} {
		cfg := withNativePlanCatalog(stamped, catalog)
		encoded, _ := json.Marshal(catalog)
		hash := sha256.Sum256(encoded)
		if cfg.CatalogFingerprint != hex.EncodeToString(hash[:]) || !reflect.DeepEqual(cfg.ToolCatalog, catalog) {
			t.Fatal("shared catalog derivation normalized production representation", cfg)
		}
	}
	if withNativePlanCatalog(stamped, nil).CatalogFingerprint == withNativePlanCatalog(stamped, []workflows.ToolDefinition{}).CatalogFingerprint {
		t.Fatal("nil and empty catalog fingerprints were normalized")
	}
}

func TestPlanVerificationConfigSelectorsUseActualSourcePaths(t *testing.T) {
	for _, tc := range []struct {
		name  string
		path  string
		valid bool
	}{
		{"root", "agents.yml", true},
		{"nested", "config/agents.yml", true},
		{"dot", "./agents.yml", false},
		{"traversal", "../agents.yml", false},
		{"expression", "${{ inputs.config }}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := planVerificationRecord{Version: 1, Policy: planPolicyRevision, PlanSHA256: strings.Repeat("a", 64), SourceSHA256: strings.Repeat("b", 64), Build: buildinfo.Metadata(), Config: tc.path, Workflow: "workflows/main.yml"}
			raw, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			_, codecErr := decodePlanVerificationRecord(raw)
			_, sourceErr := workflows.CaptureNativePlan(t.Context(), []workflows.NativePlanSource{{Classification: "nonsecret", Input: workflows.AssetInput{Path: tc.path, Mode: 0644, Data: []byte("version: 1\n")}}})
			if (codecErr == nil) != tc.valid || (sourceErr == nil) != tc.valid {
				t.Fatal("private selector codec disagrees with the actual source path rule", codecErr, sourceErr)
			}
		})
	}
}
