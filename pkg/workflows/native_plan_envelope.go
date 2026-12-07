package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/dk-code-factory/agent-workflow/internal/contextfailure"
)

// NativePlanEnvelope declares orchestration identities, never effect authority.
// Version 1 admits ordinary captured commands/containers, registered actions,
// secret references and runtime-dependent native occurrences. Every actual
// occurrence still passes the configured executor's admission and recovery gates.
// Host-defined controller ActionRunner/ActionFactory implementations are excluded.
type NativePlanEnvelope struct {
	Version            int                       `json:"version"`
	Package            *NativePlanPackage        `json:"package,omitempty"`
	BoundaryIdentity   string                    `json:"boundary_identity,omitempty"`
	RequestID          string                    `json:"request_id,omitempty"`
	SecretRefs         map[string]string         `json:"secret_refs,omitempty"`
	ApplicationActions map[string]ActionContract `json:"application_actions,omitempty"`
	CapacityProfile    string                    `json:"capacity_profile,omitempty"`
}

// NativePlanPackage selects exact captured paths. No installation or host read
// supplies missing bytes. Binding.Assets must be nil before owned staging.
type NativePlanPackage struct {
	Binding PackageBinding `json:"binding"`
	Paths   []string       `json:"paths"`
}

// NativePlanBoundary describes a declared source boundary. Pending is explicit:
// this evidence cannot start a process, resolve a secret or invoke an action.
type NativePlanBoundary struct {
	Coordinate string `json:"coordinate"`
	Kind       string `json:"kind"`
	Identity   string `json:"identity"`
	Status     string `json:"status"`
}

var nativePlanSecretReference = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func nativePlanEnvelopeValue(e *NativePlanEnvelope) (any, error) {
	if e == nil {
		return nil, nil
	}
	if _, err := nativePlanEnvelopeCapacity(e); err != nil {
		return nil, err
	}
	if e.Version != 1 || len(e.RequestID) > 128 || strings.ContainsAny(e.RequestID, "\x00\r\n") || containsExpression(e.RequestID) {
		return nil, fmt.Errorf("invalid_plan_envelope")
	}
	for name, ref := range e.SecretRefs {
		if !idPattern.MatchString(name) || !nativePlanSecretReference.MatchString(ref) {
			return nil, fmt.Errorf("invalid_secret_reference")
		}
	}
	if p := e.Package; p != nil {
		b := p.Binding
		ref, err := CanonicalLocalRef(b.Workflow)
		if err != nil || ref != b.Workflow || b.Version != 1 || b.Assets != nil || b.Name == "" || b.PackageVersion == "" || b.EngineVersion == "" || b.Skill == "" || len(b.Digest) != 64 || !hexID(b.Digest) || len(p.Paths) == 0 || len(p.Paths) > MaxHelperFiles {
			return nil, fmt.Errorf("invalid_package_envelope")
		}
		if b.Dispatch != nil && (b.Dispatch.Validate(b.Skill) != nil || e.RequestID == "") {
			return nil, fmt.Errorf("invalid_package_envelope")
		}
		seen := map[string]bool{}
		for _, name := range p.Paths {
			canonical, err := assetPath(name)
			if err != nil || canonical != name || seen[name] {
				return nil, fmt.Errorf("invalid_package_envelope")
			}
			seen[name] = true
		}
	}
	for name, a := range e.ApplicationActions {
		if name != a.Name || !idPattern.MatchString(name) || a.Implementation == "" || len(a.Fingerprint) != 64 || !hexID(a.Fingerprint) || (a.Effect != ActionReadOnly && a.Effect != ActionExternalMutation) {
			return nil, fmt.Errorf("invalid_action_envelope")
		}
		if !json.Valid(a.InputSchema) || !json.Valid(a.OutputSchema) {
			return nil, fmt.Errorf("invalid_action_envelope")
		}
		fingerprint := a.Fingerprint
		a.Fingerprint = ""
		if actionHash(a) != fingerprint {
			return nil, fmt.Errorf("invalid_action_envelope")
		}
	}
	// Only concrete engine-owned structs reach Marshal; no callbacks or custom
	// marshalers are accepted from arbitrary captured input values.
	raw, err := json.Marshal(e)
	if err != nil || len(raw) > 1<<20 {
		return nil, fmt.Errorf("invalid_plan_envelope")
	}
	var value any
	if decodeJSONWithNumbers(raw, &value) != nil || nativePlanCredentialMaterial(value) {
		return nil, fmt.Errorf("input_identity_unverified")
	}
	return value, nil
}

// ExecutionCapacity returns the finite scheduler capacity declared by the
// captured envelope. It does not change or initialize any executor boundary.
func (c *NativePlanCapture) ExecutionCapacity() (int, error) {
	if c == nil {
		return 0, nativePlanInvalid()
	}
	return nativePlanEnvelopeCapacity(c.selection.Envelope)
}

func nativePlanEnvelopeCapacity(env *NativePlanEnvelope) (int, error) {
	if env == nil {
		return 4, nil
	}
	if env.Version != 1 {
		return 0, fmt.Errorf("invalid_plan_envelope")
	}
	switch env.CapacityProfile {
	case "":
		return 4, nil
	case "single-slot-v1":
		return 1, nil
	default:
		return 0, fmt.Errorf("invalid_plan_envelope")
	}
}

func (c *NativePlanCapture) packageSource(ctx context.Context) (*PackageSource, error) {
	if c == nil || c.selection.Envelope == nil || c.selection.Envelope.Package == nil {
		return nil, nil
	}
	p := c.selection.Envelope.Package
	source := &PackageSource{Binding: p.Binding}
	for _, name := range p.Paths {
		found := false
		for _, s := range c.sources {
			if s.Input.Path == name {
				source.Entries = append(source.Entries, s.Input)
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("missing_package_source")
		}
	}
	b, err := c.packageManifest(ctx, source.Entries)
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return nil, err
		}
		return nil, fmt.Errorf("package_identity_changed")
	}
	if b.ID != source.Binding.Digest {
		return nil, fmt.Errorf("package_identity_changed")
	}
	return source, nil
}

// packageManifest derives a fresh detached subset of the immutable manifest
// already established by CaptureNativePlan. Package validation needs metadata,
// not another full copy of the same private source bytes. All current physical
// source reads and owned family/row checks remain outside this pure projection.
func (c *NativePlanCapture) packageManifest(ctx context.Context, inputs []AssetInput) (*AssetBundle, error) {
	if c.bundle == nil {
		bundle, _, _, err := describeAssetSource(ctx, inputs)
		return bundle, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(inputs) > MaxHelperFiles {
		return nil, fmt.Errorf("retained asset source exceeds 4096 entries")
	}
	byPath := make(map[string]AssetEntry, len(c.bundle.Entries))
	for _, entry := range c.bundle.Entries {
		byPath[entry.Path] = entry
	}
	bundle := &AssetBundle{Version: AssetBundleVersion, Entries: make([]AssetEntry, 0, len(inputs))}
	var total int64
	for _, input := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if input.Mode & ^(fs.ModeDir|0777) != 0 || int64(len(input.Data)) > MaxHelperBytes-total {
			return nil, fmt.Errorf("unsupported source mode or retained asset byte limit: %s", input.Path)
		}
		total += int64(len(input.Data))
		entry, ok := byPath[input.Path]
		if !ok {
			return nil, fmt.Errorf("missing_package_source")
		}
		bundle.Entries = append(bundle.Entries, entry)
	}
	sort.Slice(bundle.Entries, func(i, j int) bool { return bundle.Entries[i].Path < bundle.Entries[j].Path })
	if _, err := assetDirectories(bundle.Entries); err != nil {
		return nil, err
	}
	bundle.ID = assetBundleID(bundle.Entries)
	return bundle, nil
}

func (c *NativePlanCapture) validateEnvelope(ctx context.Context, entry string, all map[string]*Workflow) error {
	if c.selection.Envelope == nil {
		return nil
	}
	env := c.selection.Envelope
	p, err := c.packageSource(ctx)
	if err != nil {
		if contextfailure.InterruptionOnly(err) {
			return err
		}
		return fmt.Errorf("invalid_package_envelope")
	}
	if p != nil && p.Binding.Workflow != entry {
		return fmt.Errorf("invalid_package_envelope")
	}
	if root := all[entry]; root != nil && root.On.WorkflowCall != nil {
		for name, spec := range root.On.WorkflowCall.Secrets {
			if spec.Required && env.SecretRefs[name] == "" {
				return fmt.Errorf("missing_secret_reference")
			}
		}
	}
	for ref, w := range all {
		for _, j := range w.Jobs {
			switch mapping := j.Secrets.(type) {
			case nil:
			case string:
				if mapping != "inherit" {
					return fmt.Errorf("invalid_secret_mapping")
				}
			case map[string]any:
				for name, value := range mapping {
					text, ok := value.(string)
					if !ok || !wholeExpression(text) {
						return fmt.Errorf("invalid_secret_mapping")
					}
					expression := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, "${{"), "}}"))
					if !strings.HasPrefix(expression, "secrets.") || !idPattern.MatchString(name) || !idPattern.MatchString(strings.TrimPrefix(expression, "secrets.")) {
						return fmt.Errorf("invalid_secret_mapping")
					}
				}
			default:
				return fmt.Errorf("invalid_secret_mapping")
			}
			declarations := []string{}
			if j.Container != nil {
				declarations = append(declarations, j.Container.Files...)
			}
			for _, s := range lifecycleSteps(j.Steps) {
				if s.Uses == "agent/run" && hasChecklist(s) {
					return fmt.Errorf("unsupported_checklist_envelope")
				}
				declarations = append(declarations, s.Files...)
				if IsControllerAction(s.Uses) {
					return fmt.Errorf("unsupported_controller_action_envelope")
				}
				if isApplicationAction(s.Uses) {
					if _, ok := env.ApplicationActions[strings.TrimPrefix(s.Uses, "action/")]; !ok {
						return fmt.Errorf("unbound_application_action")
					}
				}
			}
			for _, declaration := range declarations {
				name, err := assetPath(path.Join(path.Dir(ref), declaration))
				if err != nil {
					return fmt.Errorf("invalid_helper_source")
				}
				found := false
				for key := range c.files {
					if key == name || strings.HasPrefix(key, strings.TrimSuffix(name, "/")+"/") {
						found = true
					}
				}
				if !found {
					return fmt.Errorf("missing_helper_source")
				}
			}
		}
	}
	return nil
}
