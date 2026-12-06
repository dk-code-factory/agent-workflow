package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/plugins"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"gopkg.in/yaml.v3"
)

const identityCaptureWorkflow = `on:
  workflow_call:
    inputs: {request: {type: string, required: true}}
    outputs: {identity: {value: '${{ jobs.capture.outputs.identity }}'}}
jobs:
  capture:
    container: ubuntu:24.04
    steps:
    - id: identity
      argv: [captured-helper]
      protocol: action-v1
      caller-deadline: original-context-v1
      effect: external_mutation
      input-schema: {type: object}
      output-schema: {type: object}
      input: {request: '${{ inputs.request }}'}
    outputs: {identity: '${{ steps.identity.outputs }}'}
`

type identityCaptureBoundary struct {
	installedHelperBoundary
	controlMu sync.Mutex
	controls  []*workflows.HelperCallerDeadline
	executed  []string
}

func admittedIdentityCapture(t *testing.T, duration time.Duration) (*Server, *Client, plugins.DispatchIdentityCaptureIntent, plugins.DispatchWorkflowIntent, workflows.DispatchIdentityCaptureResult, context.Context) {
	t.Helper()
	requirePureTestIdentity(t)
	workspace := sessionWorkspace(t)
	capture, workflow := identityCaptureIntents(t, workspace)
	server, client, _ := startSessionController(t, workspace, &identityCaptureBoundary{})
	ctx := callerContext(t, callerEnd(t, duration))
	plan, _, _, err := server.captureDispatcherPlan(ctx, capture.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	capture.ExpectedIdentity = plan.Identity
	var projection workflows.DispatchProjection
	if err = client.CallDispatcher(ctx, "POST", "/dispatcher/start-identity-capture", capture, &projection, capture.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, projection.RunID, workflows.RunStatusSucceeded)
	var result workflows.DispatchIdentityCaptureResult
	if err = client.Call(t.Context(), "POST", "/dispatcher/read-identity-capture-result", plugins.DispatchIdentityCaptureRead{Capture: capture, RunID: projection.RunID}, &result); err != nil || !result.Ready {
		t.Fatal(result, err)
	}
	workflow.CaptureIdentity = result.PlanIdentity
	return server, client, capture, workflow, result, ctx
}

func TestControllerIdentityCaptureRejectsForeignAndChangedEvidence(t *testing.T) {
	for _, injury := range []string{"scope", "identity", "inputs", "native-purpose", "stale-owner", "source", "missing-deadline", "result", "cancel"} {
		t.Run(injury, func(t *testing.T) {
			server, client, capture, workflow, result, ctx := admittedIdentityCapture(t, 30*time.Second)
			read := plugins.DispatchIdentityCaptureRead{Capture: capture, RunID: result.Capture.RunID}
			var err error
			switch injury {
			case "scope":
				read.Capture.Intent.Scope.RequestDigest = strings.Repeat("f", 64)
			case "identity":
				read.Capture.ExpectedIdentity = strings.Repeat("f", 64)
			case "inputs":
				read.Capture.Intent.Inputs = map[string]any{"request": "requests/other.json"}
			case "native-purpose":
				var value any
				if err = client.Call(t.Context(), "POST", "/dispatcher/session-result", plugins.DispatchSessionRead{Session: capture.BoundIntent(), RunID: read.RunID}, &value); err == nil {
					t.Fatal("native result borrowed helper capture")
				}
				return
			case "stale-owner", "missing-deadline", "result":
				db, openErr := sql.Open("sqlite", filepath.Join(server.Dir, "state.db"))
				if openErr != nil {
					t.Fatal(openErr)
				}
				defer db.Close()
				if injury == "stale-owner" {
					_, err = db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", read.RunID)
				} else if injury == "result" {
					_, err = db.Exec("UPDATE runs SET record=json_set(CAST(record AS TEXT),'$.outputs.identity.actor.id',999) WHERE id=?", read.RunID)
				} else {
					_, err = db.Exec("UPDATE runs SET snapshot=json_remove(CAST(snapshot AS TEXT),'$.caller_deadline') WHERE id=?", read.RunID)
				}
			case "source":
				_, snap, loadErr := server.Store.Load(t.Context(), read.RunID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				dir, pathErr := server.Store.AssetBundlePath(snap.NativePlan.Source)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				name := filepath.Join(dir, "workflows/iter-identity.yml")
				if err = os.Chmod(name, 0600); err == nil {
					err = os.WriteFile(name, []byte("changed source"), 0600)
				}
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				if _, _, err = server.identityCaptureContext(ctx, workflow.BoundIntent()); err == nil {
					t.Fatal("canceled admission accepted capture")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var output workflows.DispatchIdentityCaptureResult
			if err = client.Call(t.Context(), "POST", "/dispatcher/read-identity-capture-result", read, &output); err == nil {
				t.Fatal("changed/foreign capture accepted", injury)
			}
			if injury == "result" && !strings.Contains(err.Error(), "original action") {
				t.Fatal("changed result was not rejected by original journal join", err)
			}
		})
	}
}

func TestControllerIdentityCaptureExpiredReceiptDoesNotRenewSemanticAdmission(t *testing.T) {
	server, client, capture, workflow, result, ctx := admittedIdentityCapture(t, 3*time.Second)
	<-ctx.Done() // Let the authentic retained first end expire; never rewrite it.
	fresh := callerContext(t, callerEnd(t, 30*time.Second))
	var output workflows.DispatchIdentityCaptureResult
	if err := client.Call(fresh, "POST", "/dispatcher/read-identity-capture-result", plugins.DispatchIdentityCaptureRead{Capture: capture, RunID: result.Capture.RunID}, &output); err != nil || !output.Ready || !workflows.JSONValuesEqual(output.CallerDeadline, result.CallerDeadline) {
		t.Fatal("completed expired receipt was not observable", output, err)
	}
	if _, _, _, err := server.captureDispatcherPlan(fresh, workflow.BoundIntent()); err == nil {
		t.Fatal("fresh ingress renewed expired semantic inspection")
	}
	workflow.ExpectedIdentity = strings.Repeat("e", 64)
	workflow.ExpectedPureIdentity = strings.Repeat("f", 64)
	var root workflows.DispatchProjection
	if err := client.CallDispatcher(fresh, "POST", "/dispatcher/start-workflow", workflow, &root, workflow.Intent.Scope); err == nil {
		t.Fatal("fresh ingress renewed expired root")
	}
	runs, err := server.Store.List(t.Context())
	if err != nil || len(runs) != 1 {
		t.Fatal("expired capture admitted extra root", len(runs), err)
	}
}

func TestControllerIdentityCaptureRequiresOwnedDeadlineBeforeFirstAdmission(t *testing.T) {
	requirePureTestIdentity(t)
	workspace := sessionWorkspace(t)
	capture, _ := identityCaptureIntents(t, workspace)
	boundary := &identityCaptureBoundary{}
	server, _, _ := startSessionController(t, workspace, boundary)
	plan, _, _, err := server.captureDispatcherPlan(t.Context(), capture.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	capture.ExpectedIdentity = plan.Identity
	budget, err := workflows.CaptureCallerDeadline(callerEnd(t, 30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(capture)
	for _, injury := range []string{"missing", "boot", "scope", "expired", "duplicate", "malformed"} {
		t.Run(injury, func(t *testing.T) {
			request := httptest.NewRequest("POST", "/dispatcher/start-identity-capture", bytes.NewReader(raw))
			copy := *budget
			scope := capture.Intent.Scope
			switch injury {
			case "boot":
				copy.BootID = "00000000-0000-0000-0000-000000000000"
			case "scope":
				scope.RequestDigest = strings.Repeat("f", 64)
			case "expired":
				copy.EndNS = 1
			}
			if injury != "missing" {
				encoded, _ := json.Marshal(callerDeadlineTransport{Scope: scope, Deadline: &copy})
				request.Header.Add(callerDeadlineHeader, string(encoded))
			}
			if injury == "duplicate" {
				request.Header.Add(callerDeadlineHeader, "{}")
			} else if injury == "malformed" {
				request.Header.Set(callerDeadlineHeader, "{")
			}
			response := httptest.NewRecorder()
			if !server.dispatcherIdentityCaptureAPI(response, request) || response.Code == 200 {
				t.Fatal("unowned deadline admitted capture", injury, response.Body.String())
			}
		})
	}
	runs, err := server.Store.List(t.Context())
	if err != nil || len(runs) != 0 {
		t.Fatal("deadline refusal admitted a run", len(runs), err)
	}
	boundary.controlMu.Lock()
	defer boundary.controlMu.Unlock()
	if len(boundary.controls) != 0 {
		t.Fatal("deadline refusal invoked helper")
	}
}

func TestControllerIdentityCaptureRejectsOtherWorkflowContracts(t *testing.T) {
	requirePureTestIdentity(t)
	for _, injury := range []string{"extra-job", "extra-input", "legacy-deadline", "root-output", "helper-output", "extra-helper"} {
		t.Run(injury, func(t *testing.T) {
			workspace := sessionWorkspace(t)
			capture, _ := identityCaptureIntents(t, workspace)
			raw := identityCaptureWorkflow
			switch injury {
			case "extra-job":
				raw += "  extra:\n    steps: [{argv: [forbidden-extra-command]}]\n"
			case "extra-input":
				raw = strings.Replace(raw, "inputs: {request: {type: string, required: true}}", "inputs: {request: {type: string, required: true}, role: {type: string}}", 1)
			case "legacy-deadline":
				raw = strings.ReplaceAll(raw, "      caller-deadline: original-context-v1\n", "")
			case "root-output":
				raw = strings.Replace(raw, "${{ jobs.capture.outputs.identity }}", "${{ false }}", 1)
			case "helper-output":
				raw = strings.Replace(raw, "${{ steps.identity.outputs }}", "${{ steps.identity.outputs.actor }}", 1)
			case "extra-helper":
				at := strings.LastIndex(raw, "    outputs: {identity:")
				raw = raw[:at] + "    - id: extra\n      argv: [forbidden-extra-command]\n" + raw[at:]
			}
			if err := os.WriteFile(filepath.Join(capture.Intent.DerivedRoot, "workflows/iter-identity.yml"), []byte(raw), 0644); err != nil {
				t.Fatal(err)
			}
			packageSource, err := plugins.Capture(capture.Intent.DerivedRoot)
			if err != nil {
				t.Fatal(err)
			}
			capture.Intent.DerivedDigest = packageSource.Digest()
			boundary := &identityCaptureBoundary{}
			server, _, _ := startSessionController(t, workspace, boundary)
			report, _, _, err := server.captureDispatcherPlan(t.Context(), capture.BoundIntent())
			if err == nil && report != nil && report.Bound {
				t.Fatal("helper-only capture admitted another workflow contract", injury)
			}
			boundary.controlMu.Lock()
			defer boundary.controlMu.Unlock()
			if len(boundary.controls) != 0 {
				t.Fatal("inspection executed helper")
			}
		})
	}
}

func TestControllerIdentityCaptureJoinRechecksAfterOwnedClip(t *testing.T) {
	for _, injury := range []string{"scope", "owner"} {
		t.Run(injury, func(t *testing.T) {
			server, _, _, workflow, result, ctx := admittedIdentityCapture(t, 30*time.Second)
			owned, cancel, err := server.identityCaptureContext(ctx, workflow.BoundIntent())
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			if injury == "scope" {
				workflow.Intent.Scope.RequestDigest = strings.Repeat("f", 64)
			} else {
				db, err := sql.Open("sqlite", filepath.Join(server.Dir, "state.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err = db.Exec("UPDATE runs SET generation=generation+1 WHERE id=?", result.Capture.RunID); err != nil {
					t.Fatal(err)
				}
			}
			if err = server.recheckIdentityCaptureJoin(owned, workflow.BoundIntent()); err == nil {
				t.Fatal("owned clip replaced fresh final join fence", injury)
			}
		})
	}
}

func (b *identityCaptureBoundary) RunContainerAction(_ context.Context, r workflows.ContainerActionRequest) (workflows.ContainerActionResponse, error) {
	b.controlMu.Lock()
	defer b.controlMu.Unlock()
	b.controls = append(b.controls, r.CallerDeadline)
	valid := true
	out := workflows.ContainerActionResponse{Protocol: workflows.ContainerActionV1, Phase: r.Phase, Capabilities: []string{"bindings", "execute", "validate_checkpoint", "reconcile"}, ReadOnlyPhases: []string{"bindings", "validate_checkpoint", "reconcile"}, Bindings: json.RawMessage(`{"source":"original-helper"}`), Valid: &valid}
	if r.Phase == "execute" {
		b.executed = append(b.executed, r.Context.JobID)
		out.Result = workflows.ActionValue{Output: json.RawMessage(`{"version":1,"pr":"https://github.com/fixture/repo/pull/7","number":7,"author":{"id":11,"login":"author"},"actor":{"id":22,"login":"actor"},"authority":"none","reads":["pull_request","viewer"]}`), Evidence: json.RawMessage(`{"actual_helper":true}`), Receipt: json.RawMessage(`{"original":true}`)}
	}
	if r.Phase == "reconcile" {
		out.Outcome = "unknown"
	}
	return out, nil
}

func identityCaptureIntents(t *testing.T, workspace string, hosts ...string) (plugins.DispatchIdentityCaptureIntent, plugins.DispatchWorkflowIntent) {
	t.Helper()
	source := t.TempDir()
	writePackage(t, source, "identity-capture-fixture", "data", `on: {workflow_call: {inputs: {request: {type: string, required: true}}}}
jobs:
  main:
    container: ubuntu:24.04
    steps:
    - id: work
      argv: [captured-main-helper]
      protocol: action-v1
      caller-deadline: original-context-v1
      effect: read_only
      input-schema: {type: object}
      output-schema: {type: object}
      input: {request: '${{ inputs.request }}'}
`)
	d, err := plugins.ReadDescriptor(source)
	if err != nil {
		t.Fatal(err)
	}
	d.Skills[0].Name = "dk-pr-iter"
	d.Resources = append(d.Resources, "workflows/iter-identity.yml")
	d.Skills[0].HostDispatcher = &plugins.HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py"}
	raw, _ := yaml.Marshal(d)
	hostSource := "def dispatch(context,engine): return {}\n"
	if len(hosts) == 1 {
		hostSource = hosts[0]
	}
	for name, data := range map[string][]byte{"plugin.yaml": raw, "skills/task/SKILL.md": []byte("---\nname: dk-pr-iter\ndescription: Fixed test capture\n---\nUse the original workflow.\n"), "host/main.py": []byte(hostSource), "workflows/iter-identity.yml": []byte(identityCaptureWorkflow)} {
		name = filepath.Join(source, name)
		if err = os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(name, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	dist := filepath.Join(t.TempDir(), "dist")
	if _, err = plugins.Build(source, dist, []string{"codex", "claude"}); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(dist, "identity-capture-fixture/plugins/identity-capture-fixture")
	derived := filepath.Join(t.TempDir(), "identity-only")
	copyIdentityCaptureFixture(t, installed, derived)
	d, err = plugins.ReadDescriptor(derived)
	if err != nil {
		t.Fatal(err)
	}
	d.Skills[0].Workflow = "workflows/iter-identity.yml"
	raw, _ = yaml.Marshal(d)
	if err = os.WriteFile(filepath.Join(derived, "plugin.yaml"), raw, 0644); err != nil {
		t.Fatal(err)
	}
	original, err := plugins.Capture(installed)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := plugins.Capture(derived)
	if err != nil {
		t.Fatal(err)
	}
	host, err := original.DispatcherManifest("dk-pr-iter")
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(`{"request":"original Iter ingress"}`))
	scope := plugins.DispatchScope{Version: 1, RequestID: "original-iter", RequestDigest: hex.EncodeToString(hash[:]), Skill: "dk-pr-iter", Workspace: workspace, OriginalRoot: installed, OriginalDigest: original.Digest(), HostDigest: host.Digest()}
	capture := plugins.DispatchIdentityCaptureIntent{Intent: plugins.DispatchIntent{Scope: scope, DerivedRoot: derived, DerivedDigest: identity.Digest(), Inputs: map[string]any{"request": "requests/original.json"}}}
	root := plugins.DispatchWorkflowIntent{Intent: plugins.DispatchIntent{Scope: scope, DerivedRoot: installed, DerivedDigest: original.Digest(), Inputs: map[string]any{"request": "requests/routed-narrowed.json"}}}
	return capture, root
}

// CopyFS creates regular files with 0666 filtered by ambient umask. The
// authored host manifest binds the original permissions as well as bytes.
func copyIdentityCaptureFixture(t *testing.T, source, target string) {
	t.Helper()
	if err := os.CopyFS(target, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	preserveIdentityCaptureFixtureModes(t, source, target)
}

func preserveIdentityCaptureFixtureModes(t *testing.T, source, target string) {
	t.Helper()
	if err := filepath.WalkDir(source, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, name)
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported fixture copy mode %s", info.Mode())
		}
		return os.Chmod(filepath.Join(target, rel), info.Mode().Perm())
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDispatcherIdentityFixtureCopyPreservesExactPermissions(t *testing.T) {
	source, target := t.TempDir(), filepath.Join(t.TempDir(), "derived")
	if err := os.Mkdir(filepath.Join(source, "host"), 0750); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(source, "host/main.py")
	if err := os.WriteFile(original, []byte("exact original host source\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(target, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(target, "host/main.py")
	before, err := os.Stat(copied)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("actual CopyFS host mode before preservation: %04o, original: 0644", before.Mode().Perm())
	// Exercise the ambient group-write drift explicitly without changing this
	// process's global umask or weakening the production host-manifest guard.
	if err := os.Chmod(copied, 0664); err != nil {
		t.Fatal(err)
	}
	preserveIdentityCaptureFixtureModes(t, source, target)
	file, err := os.Stat(copied)
	if err != nil || file.Mode().Perm() != 0644 {
		t.Fatal(file, err)
	}
	directory, err := os.Stat(filepath.Join(target, "host"))
	if err != nil || directory.Mode().Perm() != 0750 {
		t.Fatal(directory, err)
	}
	got, err := os.ReadFile(copied)
	if err != nil || string(got) != "exact original host source\n" {
		t.Fatal(string(got), err)
	}
}

func TestControllerIdentityCaptureHTTPBudgetJoinLifecycle(t *testing.T) {
	requirePureTestIdentity(t)
	workspace := sessionWorkspace(t)
	capture, workflow := identityCaptureIntents(t, workspace)
	boundary := &identityCaptureBoundary{}
	server, client, stop := startSessionController(t, workspace, boundary)
	end := callerEnd(t, 30*time.Second)
	ctx := callerContext(t, end)
	plan, _, _, err := server.captureDispatcherPlan(ctx, capture.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal("configured helper-only capture", plan, err)
	}
	capture.ExpectedIdentity = plan.Identity
	var projection workflows.DispatchProjection
	if err = client.CallDispatcher(ctx, "POST", "/dispatcher/start-identity-capture", capture, &projection, capture.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, projection.RunID, workflows.RunStatusSucceeded)
	var result workflows.DispatchIdentityCaptureResult
	read := plugins.DispatchIdentityCaptureRead{Capture: capture, RunID: projection.RunID}
	if err = client.Call(t.Context(), "POST", "/dispatcher/read-identity-capture-result", read, &result); err != nil || result.Validate() != nil || !result.Ready {
		t.Fatal(result, err)
	}
	if result.CallerDeadline.EndNS > end {
		t.Fatal("capture renewed original end", result.CallerDeadline, end)
	}
	workflow.CaptureIdentity = result.PlanIdentity
	pure, err := plugins.InspectDispatchPlanPure(ctx, workflow.BoundIntent())
	if err != nil || !pure.Bound {
		t.Fatal(pure, err)
	}
	workflow.ExpectedPureIdentity = pure.Identity
	plan, _, _, err = server.captureDispatcherPlan(ctx, workflow.BoundIntent())
	if err != nil || !plan.Bound {
		t.Fatal(plan, err)
	}
	workflow.ExpectedIdentity = plan.Identity
	// A genuinely later ingress has its own longer end; the captured first end wins.
	later := callerContext(t, callerEnd(t, time.Minute))
	var root workflows.DispatchProjection
	if err = client.CallDispatcher(later, "POST", "/dispatcher/start-workflow", workflow, &root, workflow.Intent.Scope); err != nil {
		t.Fatal(err)
	}
	awaitDispatcherSessionStatus(t, client, root.RunID, workflows.RunStatusSucceeded)
	_, snapshot, err := server.Store.Load(t.Context(), root.RunID)
	if err != nil || !workflows.JSONValuesEqual(snapshot.CallerDeadline, result.CallerDeadline) {
		t.Fatal("main did not retain first capture end", snapshot.CallerDeadline, err)
	}
	boundary.controlMu.Lock()
	for _, control := range boundary.controls {
		if control == nil || control.EndNS > result.CallerDeadline.EndNS {
			boundary.controlMu.Unlock()
			t.Fatal("helper did not inherit original end", control)
		}
	}
	count := len(boundary.executed)
	boundary.controlMu.Unlock()
	if count != 2 {
		t.Fatal("extra capture/root execution", count)
	}
	stop()
	for _, root := range []string{capture.Intent.DerivedRoot, capture.Intent.Scope.OriginalRoot} {
		if err = os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
	}
	server, client, stop = startSessionController(t, workspace, boundary)
	defer stop()
	if _, err = server.lookupDispatcherBound(t.Context(), workflow.BoundIntent()); err != nil {
		t.Fatal("cold join lookup", err)
	}
	var found struct {
		Found    bool                          `json:"found"`
		Retained *workflows.DispatchProjection `json:"retained"`
	}
	if err = client.Call(t.Context(), "POST", "/dispatcher/lookup-identity-capture", capture, &found); err != nil || !found.Found || found.Retained.RunID != projection.RunID {
		t.Fatal("lost response lookup", found, err)
	}
	if err = client.Call(t.Context(), "POST", "/dispatcher/read-identity-capture-result", read, &result); err != nil {
		t.Fatal("cold receipt", err)
	}
	boundary.controlMu.Lock()
	defer boundary.controlMu.Unlock()
	if len(boundary.executed) != 2 {
		t.Fatal("recovery repeated helper work")
	}
	runs, err := server.Store.List(t.Context())
	if err != nil || len(runs) != 2 {
		t.Fatal(fmt.Sprint("extra root/capture claims ", len(runs)), err)
	}
}
