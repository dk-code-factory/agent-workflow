package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
	"os"
	"path"
	"sort"
	"testing"
)

func captureDispatchPlanSourceOrdinaryOracle(ctx context.Context, i DispatchSessionIntent, source *workflows.PackageSource) (clirunner.PlanAdmissionRequest, *workflows.PackageSource, error) {
	var request clirunner.PlanAdmissionRequest
	p := i.Provenance()
	request = clirunner.PlanAdmissionRequest{SchemaVersion: 1, NativeRole: i.NativeRole, Config: "agents.yml", WorkspaceClassification: "nonsecret", Workspace: i.Intent.Scope.Workspace, Workflow: source.Binding.Workflow, InputsClassification: "nonsecret", Inputs: i.Intent.Inputs}
	paths := make([]string, 0, len(source.Entries))
	seen := map[string]bool{}
	for _, entry := range source.Entries {
		paths = append(paths, entry.Path)
		seen[entry.Path] = true
		request.Sources = append(request.Sources, clirunner.PlanSource{Classification: "nonsecret", Input: entry})
	}
	c := newCollector(i.Intent.Scope.Workspace)
	config, err := c.read(request.Config)
	if err != nil {
		return request, nil, err
	}
	var cfg clirunner.Config
	if err = yaml.Unmarshal(config, &cfg); err != nil {
		return request, nil, fmt.Errorf("invalid workspace dispatcher configuration")
	}
	for _, role := range cfg.Agents {
		refs := append([]string{}, role.Instructions...)
		if role.Bridge != "" {
			refs = append(refs, role.Bridge)
		}
		for _, ref := range refs {
			name, err := localPath(ref)
			if err != nil || name != ref {
				return request, nil, fmt.Errorf("dispatcher configuration assets require canonical workspace-relative paths")
			}
			if _, err = c.read(path.Join(path.Dir(request.Config), name)); err != nil {
				return request, nil, err
			}
		}
		if role.Provider == "claude-sdk" && role.Bridge != "" {
			metadata := path.Join(path.Dir(role.Bridge), "node_modules/@anthropic-ai/claude-agent-sdk/package.json")
			if _, err = c.read(metadata); err != nil && !os.IsNotExist(err) {
				return request, nil, err
			}
		}
	}

	names := make([]string, 0, len(c.files))
	for name := range c.files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if seen[name] {
			return request, nil, fmt.Errorf("workspace configuration overlaps package source %s", name)
		}
		f := c.files[name]
		request.Sources = append(request.Sources, clirunner.PlanSource{Classification: "nonsecret", Input: workflows.AssetInput{Path: name, Mode: f.mode, Data: f.data}})
	}
	sort.Strings(paths)
	request.Envelope = &workflows.NativePlanEnvelope{Version: 1, Package: &workflows.NativePlanPackage{Binding: source.Binding, Paths: paths}, RequestID: p.AdmissionRequestID(), SecretRefs: i.Intent.SecretRefs}
	if ctx.Err() != nil {
		return request, nil, ctx.Err()
	}
	// Result reads never accept arbitrary coordinates outside this captured graph.
	// Inspection/admission validates the workflow closure; matching native tasks
	// are checked again when the durable result is read.
	raw, _ := json.Marshal(request)
	if len(raw) > 16<<20 {
		return request, nil, fmt.Errorf("dispatcher plan exceeds capture limit")
	}
	return request, source, nil
}

func TestDispatchWorkflowOrdinaryCaptureLiteralCompatibility(t *testing.T) {
	entry, _ := entryPureFixture(t)
	i := (DispatchWorkflowIntent{Intent: entry.Intent}).BoundIntent()
	source, err := CaptureDispatchAdmission(i.Intent)
	if err != nil {
		t.Fatal(err)
	}
	old, oldsource, olderr := captureDispatchPlanSourceOrdinaryOracle(t.Context(), i, source)
	actual, actualsource, err := captureDispatchPlanSource(t.Context(), i, source)
	before, _ := json.Marshal(old)
	after, _ := json.Marshal(actual)
	if string(before) != string(after) || oldsource != actualsource || fmt.Sprint(olderr) != fmt.Sprint(err) {
		t.Fatal("ordinary capture bytes/error changed", olderr, err)
	}
	if len(actual.Skills) != 0 || actual.Skills != nil {
		t.Fatal("ordinary capture acquired skill selection")
	}
	put(t, i.Intent.Scope.Workspace, "agents.yml", "[malformed workspace config")
	_, _, olderr = captureDispatchPlanSourceOrdinaryOracle(t.Context(), i, source)
	_, _, err = captureDispatchPlanSource(t.Context(), i, source)
	if olderr == nil || fmt.Sprint(olderr) != fmt.Sprint(err) {
		t.Fatal("ordinary config error precedence changed", olderr, err)
	}
}
