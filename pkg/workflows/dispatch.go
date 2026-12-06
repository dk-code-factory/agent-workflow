package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Absolute paths cannot be valid workflow refs, so this cannot shadow a
// definition hash. Like those hashes, this detects inconsistent retained data,
// not coordinated malicious rewrites of the database and its integrity hashes.
const DispatchSnapshotHashKey = "/$agent-workflow/dispatcher-package/v1"

func validateDispatchSnapshot(snap Snapshot) error {
	seal, present := snap.Hashes[DispatchSnapshotHashKey]
	if snap.Package == nil || snap.Package.Dispatch == nil {
		if present {
			return fmt.Errorf("retained dispatcher provenance removed")
		}
		return nil
	}
	if !present || seal != actionHash(snap.Package) {
		return fmt.Errorf("retained dispatcher identity seal differs")
	}
	p := snap.Package.Dispatch
	if snap.RequestID != "" && snap.RequestID != p.AdmissionRequestID() {
		return fmt.Errorf("retained dispatcher request differs")
	}
	return p.Validate(snap.Package.Skill)
}

// DispatchProvenance correlates immutable sources and consumer intent. It is
// neither evidence that developer code ran nor execution/provider authority.
// Installation paths and caller payloads are deliberately absent.
type DispatchProvenance struct {
	NativeRole      string `json:"native_role,omitempty"`
	CorrelationKey  string `json:"correlation_key,omitempty"`
	AdmissionID     string `json:"admission_id,omitempty"`
	Purpose         string `json:"purpose,omitempty"`
	ResultWorkflow  string `json:"result_workflow,omitempty"`
	ResultJob       string `json:"result_job,omitempty"`
	ResultStep      string `json:"result_step,omitempty"`
	Version         int    `json:"version"`
	RequestID       string `json:"request_id"`
	RequestDigest   string `json:"request_digest"`
	WorkspaceDigest string `json:"workspace_digest"`
	SourceDigest    string `json:"source_digest"`
	HostDigest      string `json:"host_digest"`
	Skill           string `json:"skill"`
}

// DispatchSessionRequestID names a subsidiary session within its enclosing request.
// Source/capture/workspace changes deliberately retain the key so admission can
// reject a conflicting reuse instead of creating another session.
func DispatchSessionRequestID(request, correlation string) string {
	raw, _ := json.Marshal([]string{request, correlation})
	sum := sha256.Sum256(raw)
	return "dispatch-session-" + hex.EncodeToString(sum[:])
}

func (p DispatchProvenance) AdmissionRequestID() string {
	if p.CorrelationKey != "" {
		return p.AdmissionID
	}
	return p.RequestID
}

func (p DispatchProvenance) Validate(skill string) error {
	if p.CorrelationKey != "" {
		if p.NativeRole != "" && (len(p.NativeRole) > 128 || !nativeRoleNamePattern.MatchString(p.NativeRole)) {
			return fmt.Errorf("invalid dispatcher native role selection")
		}
		if len(p.CorrelationKey) > 128 || !utf8.ValidString(p.CorrelationKey) || strings.TrimSpace(p.CorrelationKey) == "" || strings.ContainsAny(p.CorrelationKey, "\x00\r\n") || p.AdmissionID != DispatchSessionRequestID(p.RequestID, p.CorrelationKey) {
			return fmt.Errorf("invalid dispatcher session correlation")
		}
		if p.Purpose == IterIdentityCapturePurpose {
			if p.Skill != "dk-pr-iter" || p.CorrelationKey != IterIdentityCaptureCorrelation || p.NativeRole != "" || p.ResultWorkflow != "" || p.ResultJob != "" || p.ResultStep != "" {
				return fmt.Errorf("invalid identity capture purpose")
			}
		} else {
			if p.Purpose != "validation" && p.Purpose != "configuration" && p.Purpose != "clarification" {
				return fmt.Errorf("unsupported dispatcher session purpose")
			}
			canonical, err := CanonicalLocalRef(p.ResultWorkflow)
			if err != nil || canonical != p.ResultWorkflow || p.ResultJob == "" || p.ResultStep == "" {
				return fmt.Errorf("invalid dispatcher result selection")
			}
		}
	} else if p.Purpose == "workflow" {
		if p.NativeRole != "" && (len(p.NativeRole) > 128 || !nativeRoleNamePattern.MatchString(p.NativeRole)) {
			return fmt.Errorf("invalid dispatcher native role selection")
		}
		if p.AdmissionID != "" || p.ResultWorkflow != "" || p.ResultJob != "" || p.ResultStep != "" {
			return fmt.Errorf("enclosing workflow cannot select subsidiary coordinates")
		}
	} else if p.NativeRole != "" || p.AdmissionID != "" || p.Purpose != "" || p.ResultWorkflow != "" || p.ResultJob != "" || p.ResultStep != "" {
		return fmt.Errorf("dispatcher session binding requires correlation")
	}

	if p.Version != 1 || p.RequestID == "" || len(p.RequestID) > 128 || !utf8.ValidString(p.RequestID) || strings.ContainsAny(p.RequestID, "\x00\r\n") || p.Skill != skill || skill == "" {
		return fmt.Errorf("invalid dispatcher request/skill identity")
	}
	for _, digest := range []string{p.RequestDigest, p.WorkspaceDigest, p.SourceDigest, p.HostDigest} {
		if len(digest) != 64 || !hexID(digest) {
			return fmt.Errorf("invalid dispatcher content identity")
		}
	}
	return nil
}

// DispatchPackageIdentity omits asset storage paths and source manifests.
type DispatchPackageIdentity struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	EngineVersion string `json:"engine_version"`
	Skill         string `json:"skill"`
	Workflow      string `json:"workflow"`
	Digest        string `json:"digest"`
	HostDigest    string `json:"host_digest"`
}

// DispatchProjection is intentionally smaller than Run or Snapshot: no outputs,
// input values, secrets, source bytes, roles, budgets or provider configuration.
type DispatchProjection struct {
	Version    int                     `json:"version"`
	RunID      string                  `json:"run_id"`
	Status     string                  `json:"status"`
	Package    DispatchPackageIdentity `json:"package"`
	Provenance DispatchProvenance      `json:"provenance"`
}

func (p *DispatchProjection) Validate() error {
	if p == nil || p.Version != 1 || len(p.RunID) != 32 || !hexID(p.RunID) || p.Status == "" || p.Package.Name == "" || p.Package.Version == "" || p.Package.EngineVersion == "" || len(p.Package.Digest) != 64 || !hexID(p.Package.Digest) || p.Package.HostDigest != p.Provenance.HostDigest {
		return fmt.Errorf("invalid retained dispatcher projection")
	}
	canonical, err := CanonicalLocalRef(p.Package.Workflow)
	if err != nil || canonical != p.Package.Workflow {
		return fmt.Errorf("invalid retained dispatcher workflow identity")
	}
	return p.Provenance.Validate(p.Package.Skill)
}

func (s *SQLiteStore) dispatchProjection(ctx context.Context, run *Run, snap Snapshot) (*DispatchProjection, error) {
	if snap.Package == nil || snap.Package.Dispatch == nil {
		return nil, fmt.Errorf("run has no retained dispatcher provenance")
	}
	b, p := snap.Package, *snap.Package.Dispatch
	if err := p.Validate(b.Skill); err != nil {
		return nil, err
	}
	if snap.RequestID != "" && snap.RequestID != p.AdmissionRequestID() {
		return nil, fmt.Errorf("retained dispatcher request identity differs")
	}
	if err := s.verifyPackageAssets(ctx, run.ID, snap); err != nil {
		return nil, err
	}
	projection := &DispatchProjection{Version: 1, RunID: run.ID, Status: run.Status, Package: DispatchPackageIdentity{Name: b.Name, Version: b.PackageVersion, EngineVersion: b.EngineVersion, Skill: b.Skill, Workflow: b.Workflow, Digest: b.Digest, HostDigest: p.HostDigest}, Provenance: p}
	return projection, projection.Validate()
}

// DispatchRequest uses the existing durable admission journal. sql.ErrNoRows is
// a missing lookup, never permission to launch a new request. No installation
// or developer code is consulted, so recovery survives source removal.
func (s *SQLiteStore) DispatchRequest(ctx context.Context, requestID string) (*DispatchProjection, error) {
	run, snap, err := s.AdmissionRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if snap.RequestID != requestID {
		return nil, fmt.Errorf("retained admission request identity differs")
	}
	return s.dispatchProjection(ctx, run, snap)
}

func (s *SQLiteStore) DispatchRun(ctx context.Context, runID string) (*DispatchProjection, error) {
	run, snap, err := s.Load(ctx, runID)
	if err != nil {
		return nil, err
	}
	return s.dispatchProjection(ctx, run, snap)
}
