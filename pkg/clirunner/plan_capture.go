package clirunner

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"reflect"
	"sort"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func loadCapturedConfig(ctx context.Context, request PlanAdmissionRequest, sources *workflows.NativePlanCapture) (Config, []string, string) {
	configData, _ := sources.ReadFile(request.Config)
	cfg, err := decodeConfig(configData)
	if err != nil {
		return cfg, nil, "invalid_config"
	}
	ids := make([]string, 0, len(cfg.Agents))
	for id := range cfg.Agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	instructionBudget := workflows.MaxHelperBytes
	for _, id := range ids {
		agent := cfg.Agents[id]
		agent, err = inheritRoleExecution(cfg, id, agent)
		if err != nil {
			return cfg, nil, "invalid_execution_inheritance"
		}
		endpoint, err := url.Parse(agent.Authentication.Endpoint)
		if err != nil || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || agent.Authentication.Endpoint != "" && (endpoint.Host == "" || endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return cfg, nil, "unsafe_credential_endpoint"
		}
		missing := false
		agent, err = loadRoleInstructions(ctx, agent, func(ref string) ([]byte, error) {
			data, ok := sources.ReadFile(planSourceReference(request, ref))
			if !ok {
				missing = true
				return nil, fmt.Errorf("missing instruction resource")
			}
			return data, nil
		}, &instructionBudget)
		if err != nil {
			if contextfailure.InterruptionOnly(err) {
				return cfg, nil, "canceled"
			}
			if missing {
				return cfg, nil, "missing_instruction_resource"
			}
			return cfg, nil, "invalid_instruction_resource"
		}
		cfg.Agents[id] = agent
	}
	if err := cfg.Validate(); err != nil {
		return cfg, nil, "invalid_config"
	}
	if request.NativeRole != "" {
		if _, _, err := checkNativeTaskRole(cfg, request.NativeRole); err != nil {
			return cfg, nil, "unsupported_selected_native_role"
		}
		cfg.AgentRuntime = request.NativeRole
	}
	return cfg, ids, ""
}

// These private primitives do not enable Run/Prepare or restore snapshots. A
// later before-effects gate must consume this same capture and retain it using
// owned assets. Neither submitted reports nor supplied engine maps are accepted.
type capturedPlan struct {
	request  PlanAdmissionRequest
	sources  *workflows.NativePlanCapture
	identity string
	build    map[string]string
}

type planCaptureRecord struct {
	Version  int                  `json:"version"`
	Policy   string               `json:"policy"`
	Identity string               `json:"identity"`
	Build    map[string]string    `json:"build"`
	Request  PlanAdmissionRequest `json:"request"`
}

func capturePlan(ctx context.Context, request PlanAdmissionRequest) (*capturedPlan, error) {
	// Inspection validates all identities/classification before a private record
	// can exist. It always uses this engine's actual build metadata.
	inspection := inspectPlanOwned(ctx, request, buildinfo.Metadata(), false, nil)
	report := inspection.report
	if !report.Bound {
		if report.interruption != nil {
			return nil, report.interruption
		}
		return nil, fmt.Errorf("plan_unadmitted")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sources := inspection.capture
	if sources == nil || !reflect.DeepEqual(report.Build, buildinfo.Metadata()) {
		return nil, fmt.Errorf("invalid_plan_capture")
	}
	record := sources.Record()
	// The inspector owns these bytes. Reentrant contexts or caller aliases
	// cannot pair its report with a subsequently changed request.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	selection, err := workflows.CaptureNativePlan(ctx, nil, workflows.NativePlanSelection{Classification: request.InputsClassification, Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace, Envelope: request.Envelope, NativeRole: request.NativeRole})
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return nil, err
		}
		return nil, fmt.Errorf("invalid_plan_capture")
	}
	if len(request.Sources) != len(record.Sources) || !reflect.DeepEqual(selection.Selection(), record.Selection) {
		return nil, fmt.Errorf("invalid_plan_capture")
	}
	for i, source := range request.Sources {
		expected := record.Sources[i]
		if source.Classification != expected.Classification || source.Input.Path != expected.Input.Path || source.Input.Mode != expected.Input.Mode || !bytes.Equal(source.Input.Data, expected.Input.Data) {
			return nil, fmt.Errorf("invalid_plan_capture")
		}
	}
	request.Sources, request.Inputs, request.Skills, request.Envelope = record.Sources, record.Selection.Inputs, record.Selection.Skills, record.Selection.Envelope
	capture := &capturedPlan{request: request, sources: sources, identity: report.Identity, build: maps.Clone(report.Build)}
	if _, err := capture.executionConfig(); err != nil {
		return nil, err
	}
	return capture, nil
}

// capturePlanOwned is entered only by actual-engine recapture of an opaque
// source. No submitted request/report can select this ownership route. Every
// admission still runs; only whole-source Record exports are deferred until an
// actual durable/public record is requested.
func capturePlanOwned(ctx context.Context, source *workflows.NativePlanCapture, config, entry string) (*capturedPlan, error) {
	inspection, request := inspectPlanCapture(ctx, source, config, entry, buildinfo.Metadata(), nil)
	report := inspection.report
	if !report.Bound {
		if report.interruption != nil {
			return nil, report.interruption
		}
		return nil, fmt.Errorf("plan_unadmitted")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sources := inspection.capture
	if sources == nil || !reflect.DeepEqual(report.Build, buildinfo.Metadata()) || sources.Identity() != source.Identity() {
		return nil, fmt.Errorf("invalid_plan_capture")
	}
	selection := sources.Selection()
	// Retain the original post-report, empty-source selection-constructor
	// observation here. Moving it into RevalidateOwned would precede config
	// parsing and change malformed-input versus cancellation precedence.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	checked, err := workflows.CaptureNativePlan(ctx, nil, workflows.NativePlanSelection{Classification: request.InputsClassification, Inputs: request.Inputs, Skills: request.Skills, Workspace: request.Workspace, Envelope: request.Envelope, NativeRole: request.NativeRole})
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return nil, err
		}
		return nil, fmt.Errorf("invalid_plan_capture")
	}
	if !reflect.DeepEqual(checked.Selection(), selection) {
		return nil, fmt.Errorf("invalid_plan_capture")
	}
	capture := &capturedPlan{request: request, sources: sources, identity: report.Identity, build: maps.Clone(report.Build)}
	if _, err := capture.executionConfig(); err != nil {
		return nil, err
	}
	return capture, nil
}

func (c *capturedPlan) record() planCaptureRecord {
	if c == nil {
		return planCaptureRecord{}
	}
	request := c.request
	record := c.sources.Record()
	request.Sources, request.Inputs, request.Skills, request.Envelope = record.Sources, record.Selection.Inputs, record.Selection.Skills, record.Selection.Envelope
	return planCaptureRecord{Version: 1, Policy: planPolicyRevision, Identity: c.identity, Build: maps.Clone(c.build), Request: request}
}

func restorePlanCapture(ctx context.Context, record planCaptureRecord) (*capturedPlan, error) {
	if record.Version != 1 || record.Policy != planPolicyRevision || planDigest(record.Build) != planDigest(buildinfo.Metadata()) {
		return nil, fmt.Errorf("plan_capture_identity_changed")
	}
	capture, err := capturePlan(ctx, record.Request)
	if err != nil {
		return nil, err
	}
	if capture.identity != record.Identity {
		return nil, fmt.Errorf("plan_capture_identity_changed")
	}
	return capture, nil
}

// workspaceConfig preserves the original default for comparison with the actual
// controller. The source bytes are never rewritten to express a scoped selector.
func (c *capturedPlan) workspaceConfig() (Config, error) {
	copy := *c
	copy.request.NativeRole = ""
	return copy.executionConfig()
}

func (c *capturedPlan) executionConfig() (Config, error) {
	if c == nil {
		return Config{}, fmt.Errorf("invalid_plan_capture")
	}
	cfg, _, code := loadCapturedConfig(context.Background(), c.request, c.sources)
	if code != "" {
		return Config{}, fmt.Errorf("%s", code)
	}
	configPath := filepath.Join(c.request.Workspace, filepath.FromSlash(c.request.Config))
	if cfg.Controller.TempDirectory != "" && !filepath.IsAbs(cfg.Controller.TempDirectory) {
		cfg.Controller.TempDirectory = filepath.Join(filepath.Dir(configPath), cfg.Controller.TempDirectory)
	}
	for id, agent := range cfg.Agents {
		// Ordinary loading captures managed manifests even for sibling roles.
		// No ambient managed-source discovery is admitted by this capture path.
		if agent.ManagedBuild != nil {
			return Config{}, fmt.Errorf("managed_capture_unsupported")
		}
		cfg.Agents[id] = resolveRoleConfigPaths(configPath, agent)
	}
	return cfg, cfg.Validate()
}
