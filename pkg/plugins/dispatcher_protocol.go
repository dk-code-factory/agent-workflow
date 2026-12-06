package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func decodeDispatchPayload(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	depth := 0
	var visit func() error
	visit = func() error {
		depth++
		defer func() { depth-- }()
		if depth > 128 {
			return fmt.Errorf("dispatcher JSON nesting exceeds limit")
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		if delimiter, ok := token.(json.Delim); ok {
			keys := map[string]bool{}
			for d.More() {
				if delimiter == '{' {
					key, err := d.Token()
					if err != nil {
						return err
					}
					name, ok := key.(string)
					if !ok || keys[name] {
						return fmt.Errorf("duplicate or invalid dispatcher JSON key")
					}
					keys[name] = true
				}
				if err := visit(); err != nil {
					return err
				}
			}
			_, err = d.Token()
		}
		return err
	}
	if err := visit(); err != nil {
		return err
	}
	return decodeDispatcherJSON(raw, out)
}

// DispatchScope identifies a consumer intent, not permission or proof that its
// semantic procedure ran. Dispatch constructs it from captured request bytes.
type DispatchScope struct {
	Version        int    `json:"version"`
	RequestID      string `json:"request_id"`
	RequestDigest  string `json:"request_digest"`
	Skill          string `json:"skill"`
	Workspace      string `json:"workspace"`
	OriginalRoot   string `json:"original_root"`
	OriginalDigest string `json:"original_digest"`
	HostDigest     string `json:"host_digest"`
}

func (s DispatchScope) Provenance() workflows.DispatchProvenance {
	hash := sha256.Sum256([]byte(s.Workspace))
	return workflows.DispatchProvenance{Version: s.Version, RequestID: s.RequestID, RequestDigest: s.RequestDigest, WorkspaceDigest: hex.EncodeToString(hash[:]), SourceDigest: s.OriginalDigest, HostDigest: s.HostDigest, Skill: s.Skill}
}

func dispatchRoot(root string) bool { return filepath.IsAbs(root) && filepath.Clean(root) == root }
func dispatchDigest(d string) bool  { return len(d) == 64 && strings.Trim(d, "0123456789abcdef") == "" }

func (s DispatchScope) Validate() error {
	if !dispatchRoot(s.Workspace) || !dispatchRoot(s.OriginalRoot) {
		return fmt.Errorf("dispatcher requires exact absolute workspace and source root")
	}
	return s.Provenance().Validate(s.Skill)
}

type DispatchIntent struct {
	Scope         DispatchScope     `json:"scope"`
	DerivedRoot   string            `json:"derived_root"`
	DerivedDigest string            `json:"derived_digest"`
	Inputs        map[string]any    `json:"inputs,omitempty"`
	SecretRefs    map[string]string `json:"secret_refs,omitempty"`
	TaskGroup     string            `json:"task_group,omitempty"`
}

var dispatchEnvironment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (i DispatchIntent) Validate() error {
	if err := i.Scope.Validate(); err != nil {
		return err
	}
	if !dispatchRoot(i.DerivedRoot) || !dispatchDigest(i.DerivedDigest) {
		return fmt.Errorf("dispatcher requires exact derived root and digest")
	}
	for name, ref := range i.SecretRefs {
		if name == "" || !dispatchEnvironment.MatchString(ref) {
			return fmt.Errorf("dispatcher secrets require named environment references")
		}
	}
	if i.TaskGroup != "" {
		if err := workflows.ValidateTaskGroup(i.TaskGroup); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(i)
	if err != nil || len(encoded) > dispatcherFrameLimit {
		return fmt.Errorf("invalid or oversized dispatcher intent")
	}
	return nil
}

// DispatcherRecordPath names the generated host record. The record identifies
// captured bytes; a self-supplied record does not authenticate an installation.
func DispatcherRecordPath(skill string) string { return path.Join("dispatchers", skill+".json") }

func dispatcherIdentity(p *CapturedPackage, skill string) (workflows.DispatchPackageIdentity, error) {
	m, err := p.DispatcherManifest(skill)
	if err != nil || m == nil {
		return workflows.DispatchPackageIdentity{}, fmt.Errorf("selected skill has no host closure: %v", err)
	}
	raw, err := p.ReadFile(DispatcherRecordPath(skill))
	if err != nil {
		return workflows.DispatchPackageIdentity{}, err
	}
	var expected HostDispatcherManifest
	if err := decodeDispatchPayload(raw, &expected); err != nil || expected.Digest() != m.Digest() {
		return workflows.DispatchPackageIdentity{}, fmt.Errorf("generated host record differs from captured closure")
	}
	d := p.Descriptor()
	binding, _ := p.Binding(skill)
	return workflows.DispatchPackageIdentity{Name: d.Name, Version: d.Version, EngineVersion: d.EngineVersion, Skill: skill, Workflow: binding.Workflow, Digest: p.Digest(), HostDigest: m.Digest()}, nil
}

// CaptureDispatchAdmission is preparation only. Both bridge and controller must
// call it independently; client fields cannot attest bytes to the controller.
// Normal Admission rejects host-bound skills; the dispatcher route uses this.
func CaptureDispatchAdmission(intent DispatchIntent) (*workflows.PackageSource, error) {
	_, derived, err := captureDispatchPackages(intent)
	if err != nil {
		return nil, err
	}

	binding, _ := derived.Binding(intent.Scope.Skill)
	source := derived.admission(binding)
	provenance := intent.Scope.Provenance()
	source.Binding.Dispatch = &provenance
	return source, nil
}

// captureDispatchPackages retains both exact captures for cold cross-entry checks.
func captureDispatchPackages(intent DispatchIntent) (*CapturedPackage, *CapturedPackage, error) {
	if err := intent.Validate(); err != nil {
		return nil, nil, err
	}
	original, err := Capture(intent.Scope.OriginalRoot)
	if err != nil {
		return nil, nil, err
	}
	a, err := dispatcherIdentity(original, intent.Scope.Skill)
	if err != nil {
		return nil, nil, err
	}
	derived, err := Capture(intent.DerivedRoot)
	if err != nil {
		return nil, nil, err
	}
	b, err := dispatcherIdentity(derived, intent.Scope.Skill)
	if err != nil {
		return nil, nil, err
	}
	if a.Digest != intent.Scope.OriginalDigest || a.HostDigest != intent.Scope.HostDigest || b.Digest != intent.DerivedDigest || b.HostDigest != a.HostDigest || b.Name != a.Name || b.Version != a.Version || b.EngineVersion != a.EngineVersion {
		return nil, nil, fmt.Errorf("dispatcher source, host or derived package identity differs")
	}
	return original, derived, nil
}

// Internal engine operations. Callbacks select no shell, controller
// path or provider. Missing lookup never calls Start; no failed start is retried.
type dispatcherOperations struct {
	InspectPlan           func(context.Context, DispatchSessionIntent) (*DispatchPlanEvidence, error)
	LookupSession         func(context.Context, DispatchSessionIntent) (*workflows.DispatchProjection, error)
	StartSession          func(context.Context, DispatchSessionIntent) (*workflows.DispatchProjection, error)
	SessionResult         func(context.Context, DispatchSessionRead) (*workflows.DispatchSessionResult, error)
	WorkflowStatus        func(context.Context, DispatchSessionRead) (*workflows.DispatchWorkflowStatus, error)
	WorkflowResult        func(context.Context, DispatchSessionRead) (*workflows.DispatchWorkflowResult, error)
	WaitWorkflowStatus    func(context.Context, DispatchSessionRead) (*workflows.DispatchWorkflowStatus, error)
	IdentityCaptureResult func(context.Context, DispatchSessionRead) (*workflows.DispatchIdentityCaptureResult, error)
	ReadGates             func(context.Context, DispatchSessionRead) (*workflows.DispatchGateProjection, error)
	Lookup                func(context.Context, string) (*workflows.DispatchProjection, error)
	Start                 func(context.Context, DispatchIntent) (*workflows.DispatchProjection, error)
	Inspect               func(context.Context, string) (*workflows.DispatchProjection, error)
}

type dispatcherBridge struct {
	scope        DispatchScope
	ops          dispatcherOperations
	mu           sync.Mutex
	attempted    bool
	identityClip *dispatcherIdentityClip
	sessions     map[string]bool
}

func newDispatcherBridge(scope DispatchScope, request json.RawMessage, ops dispatcherOperations) (*dispatcherBridge, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	hash := sha256.Sum256(request)
	if len(request) > dispatcherFrameLimit || !json.Valid(request) || hex.EncodeToString(hash[:]) != scope.RequestDigest {
		return nil, fmt.Errorf("original dispatcher request content differs")
	}
	return &dispatcherBridge{scope: scope, ops: ops, sessions: map[string]bool{}}, nil
}

var errDispatchUncertain = errors.New("dispatcher start uncertain; reconcile the original request before any effect decision")

func (b *dispatcherBridge) retained(p *workflows.DispatchProjection, derived string) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Provenance != b.scope.Provenance() || p.Package.Skill != b.scope.Skill || p.Package.HostDigest != b.scope.HostDigest || p.Package.Digest != derived {
		return fmt.Errorf("retained dispatcher identity differs")
	}
	return nil
}

func (b *dispatcherBridge) handle(ctx context.Context, call dispatcherCall) (json.RawMessage, error) {
	bounded, cancel, clipErr := b.identityClipContext(ctx, call.Operation)
	if clipErr != nil {
		return nil, clipErr
	}
	defer cancel()
	ctx = bounded
	if err := b.scope.Validate(); err != nil {
		return nil, err
	}
	if call.Version != 1 || len(call.Payload) > dispatcherFrameLimit {
		return nil, fmt.Errorf("invalid dispatcher protocol version or payload size")
	}
	var result any
	switch call.Operation {
	case "inspect_component_controls_v1":
		return b.handleComponentControls(ctx, call)
	case "inspect_entry_plan_pure_v1":
		return b.handleEntryPlanPure(ctx, call)
	case "inspect_identity_capture_pure_v1", "inspect_identity_capture", "lookup_identity_capture", "start_identity_capture", "read_identity_capture_result":
		return b.handleIdentityCapture(ctx, call)
	case "inspect_workflow_reuse_v1", "inspect_workflow_pure_v1", "inspect_workflow", "lookup_workflow", "start_workflow", "workflow_status", "wait_workflow_status", "read_workflow_gates", "read_workflow_result":
		return b.handleWorkflow(ctx, call)
	case "inspect_plan_reuse_v1", "inspect_plan_pure_v1", "inspect_plan", "lookup_session", "start_session", "session_result", "read_gates":
		return b.handleSession(ctx, call)
	case "package_identity":
		var req struct {
			Root string `json:"root"`
		}
		if err := decodeDispatchPayload(call.Payload, &req); err != nil || !dispatchRoot(req.Root) {
			return nil, fmt.Errorf("invalid package identity request")
		}
		p, err := Capture(req.Root)
		if err != nil {
			return nil, err
		}
		identity, err := dispatcherIdentity(p, b.scope.Skill)
		if err != nil || identity.HostDigest != b.scope.HostDigest {
			return nil, fmt.Errorf("package host identity differs: %v", err)
		}
		result = identity
	case "lookup_request", "inspect_run":
		var req struct {
			RequestID     string `json:"request_id,omitempty"`
			RunID         string `json:"run_id,omitempty"`
			DerivedDigest string `json:"derived_digest"`
		}
		if err := decodeDispatchPayload(call.Payload, &req); err != nil || !dispatchDigest(req.DerivedDigest) {
			return nil, fmt.Errorf("invalid retained dispatcher lookup")
		}
		var p *workflows.DispatchProjection
		var err error
		if call.Operation == "lookup_request" && req.RequestID == b.scope.RequestID && req.RunID == "" && b.ops.Lookup != nil {
			p, err = b.ops.Lookup(ctx, req.RequestID)
		} else if call.Operation == "inspect_run" && req.RequestID == "" && len(req.RunID) == 32 && strings.Trim(req.RunID, "0123456789abcdef") == "" && b.ops.Inspect != nil {
			p, err = b.ops.Inspect(ctx, req.RunID)
		} else {
			return nil, fmt.Errorf("dispatcher lookup identity differs or operation unavailable")
		}
		if errors.Is(err, sql.ErrNoRows) && call.Operation == "lookup_request" {
			p, err = nil, nil
		}
		if err != nil {
			return nil, err
		}
		if p != nil {
			if err = b.retained(p, req.DerivedDigest); err != nil {
				return nil, err
			}
			if req.RunID != "" && p.RunID != req.RunID {
				return nil, fmt.Errorf("retained run identity differs")
			}
		}
		result = struct {
			Found    bool                          `json:"found"`
			Retained *workflows.DispatchProjection `json:"retained,omitempty"`
		}{p != nil, p}
	case "start":
		var intent DispatchIntent
		if err := decodeDispatchPayload(call.Payload, &intent); err != nil {
			return nil, err
		}
		if intent.Scope != b.scope || b.ops.Start == nil {
			return nil, fmt.Errorf("dispatcher start scope differs or operation unavailable")
		}
		b.mu.Lock()
		attempted := b.attempted
		b.mu.Unlock()
		if attempted {
			return nil, errDispatchUncertain
		}
		if _, err := CaptureDispatchAdmission(intent); err != nil {
			return nil, err
		}
		b.mu.Lock()
		if b.attempted {
			b.mu.Unlock()
			return nil, errDispatchUncertain
		}
		b.attempted = true
		b.mu.Unlock()
		p, err := b.ops.Start(ctx, intent)
		if err != nil {
			return nil, errors.Join(errDispatchUncertain, err)
		}
		if err = b.retained(p, intent.DerivedDigest); err != nil {
			return nil, errors.Join(errDispatchUncertain, err)
		}
		result = p
	default:
		return nil, fmt.Errorf("unsupported dispatcher operation %q", call.Operation)
	}
	return json.Marshal(result)
}
