package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// RunAuthenticatedSourceConsumerFixture is test-only. It joins a real configured
// runner to real admission/journals/source storage/capabilities while replacing
// container execution with one fixed, bounded Python consumer process. It is
// unavailable to production helpers and cannot qualify actual container mounts.
func RunAuthenticatedSourceConsumerFixture(t *testing.T, bound *NativePlanExecution, agents AgentRunner, policy runtimeexec.Policy, wrapper, mode string) AuthenticatedSourceConsumerFixtureResult {
	t.Helper()
	if mode != "source" && mode != "controlled" {
		t.Fatal("unsupported source consumer fixture mode")
	}
	if bound == nil || bound.Capture == nil || bound.Capture.selection.Envelope == nil || bound.Capture.selection.Envelope.Package == nil {
		t.Fatal("fixture requires an owned full source package capture")
	}
	store := retainedAssetStore(t)
	root := randomID()
	packageBinding := bound.Capture.selection.Envelope.Package.Binding
	e := &Executor{Store: store, Agents: agents, CommandExecution: policy, WorkspaceDir: bound.Capture.selection.Workspace, MaxParallel: 4, Slots: make(chan struct{}, 4), Workers: &WorkerManager{Store: store}, bundleOrigin: root, nativePlan: bound}
	b := &authenticatedSourceConsumerBoundary{executor: e, packageBinding: &packageBinding, wrapper: wrapper, mode: mode, t: t, start: time.Now()}
	e.Boundary = b
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run, err := e.Run(ctx, RunRequest{Ref: bound.Entry, NativePlan: bound, runID: root, Inputs: bound.Capture.selection.Inputs, RequestID: bound.Capture.selection.Envelope.RequestID, SecretRefs: bound.Capture.selection.Envelope.SecretRefs, Secrets: map[string]string{"github_token": "deterministic-source-fixture-secret"}})
	if err != nil || run == nil || run.Status != RunStatusSucceeded || b.calls != 1 || len(b.summary) == 0 {
		t.Fatalf("fixed source consumer: run=%+v calls=%d error=%v stderr=%s", run, b.calls, err, b.stderr)
	}
	return AuthenticatedSourceConsumerFixtureResult{Summary: append(json.RawMessage(nil), b.summary...), CurrentRun: b.current, CallerDeadline: b.deadline}
}

type AuthenticatedSourceConsumerFixtureResult struct {
	Summary        json.RawMessage
	CurrentRun     *HelperCurrentRun
	CallerDeadline *HelperCallerDeadline
}

type authenticatedSourceConsumerBoundary struct {
	executor       *Executor
	wrapper        string
	mode           string
	calls          int
	summary        json.RawMessage
	stderr         string
	current        *HelperCurrentRun
	deadline       *HelperCallerDeadline
	packageBinding *PackageBinding
	t              *testing.T
	start          time.Time
}

func (*authenticatedSourceConsumerBoundary) NativePlanBoundaryIdentity() string {
	return "authenticated-source-consumer-fixture-v1"
}
func (*authenticatedSourceConsumerBoundary) CheckPolicy(runtimeexec.Policy) error { return nil }
func (b *authenticatedSourceConsumerBoundary) CheckDefinitions(all map[string]*Workflow) error {
	// The actual executor copy has already admitted this package. The boundary
	// keeps only its identical captured binding for deterministic mount metadata.
	b.executor.packageBinding = b.packageBinding
	for _, w := range all {
		state, err := b.executor.bindPersistentState(w.PersistentState)
		if err != nil {
			return err
		}
		for id, job := range w.Jobs {
			if job.Container != nil && job.Container.Implementation == nil {
				job.Container.Implementation = &ContainerImplementation{ContractVersion: 1, Selection: containerapi.Selection{Transport: "authenticated-source-consumer-fixture"}, Image: containerapi.Image{ID: "authenticated-source-consumer-fixture"}, PersistentState: state}
				w.Jobs[id] = job
			}
		}
	}
	return b.executor.pinHelperBundles(context.Background(), all)
}
func (*authenticatedSourceConsumerBoundary) RunCommand(context.Context, CommandRequest) (map[string]any, error) {
	return nil, fmt.Errorf("source consumer fixture refuses arbitrary commands")
}
func (b *authenticatedSourceConsumerBoundary) RunContainerAction(ctx context.Context, request ContainerActionRequest) (ContainerActionResponse, error) {
	valid := true
	out := ContainerActionResponse{Protocol: ContainerActionV1, Phase: request.Phase, Capabilities: []string{"bindings", "execute", "validate_checkpoint", "reconcile"}, ReadOnlyPhases: []string{"bindings", "validate_checkpoint", "reconcile"}, Bindings: json.RawMessage(`{}`), Valid: &valid}
	if request.Phase != "execute" {
		if request.Phase == "reconcile" {
			out.Outcome = "unknown"
		}
		return out, nil
	}
	b.calls++
	b.t.Logf("helper execute entered at %s", time.Since(b.start))
	if b.calls != 1 || request.CallerDeadline == nil || request.Context.RunID == "" {
		return out, fmt.Errorf("fixed source consumer requires one original opted-in helper")
	}
	service, err := b.executor.newTaskStateService(ctx)
	b.t.Logf("helper endpoint prepared at %s", time.Since(b.start))
	if err != nil || service == nil {
		return out, fmt.Errorf("source consumer actual capability unavailable: %v", err)
	}
	defer service.close()
	service.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "fixture body read failed", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var op struct {
			Operation string `json:"operation"`
		}
		_ = json.Unmarshal(body, &op)
		service.ServeHTTP(w, r)
		b.t.Logf("consumer authenticated operation %s took %s", op.Operation, time.Since(start))
	})
	descriptor, revoke, err := service.capability(ctx, request.Phase, request.Context)
	if err != nil {
		return out, err
	}
	defer revoke()
	proof, err := service.readHelperSourceClosure(ctx, &helperInvocation{helperCoordinate(request.Context), request.Phase})
	b.t.Logf("helper source proof prepared at %s", time.Since(b.start))
	if err != nil {
		return out, err
	}
	b.current, b.deadline = proof.CurrentRun, request.CallerDeadline
	mount, err := service.store.HelperBundlePath(proof.HelperCapture.Bundle)
	if err != nil {
		return out, err
	}
	fence, ok := ctx.Value(fenceKey{}).(executionFence)
	if !ok {
		return out, fmt.Errorf("source consumer has no original execution fence")
	}
	envelope, err := encodeContainerRequestWithDeadline(fence, request.Context, request.Phase, request.Input, request.Bindings, request.Result, request.CallerDeadline, descriptor)
	if err != nil {
		return out, err
	}
	python := exec.CommandContext(ctx, "/usr/bin/python3", "-B", b.wrapper, "--actions-root", mount, "--socket", filepath.Join(service.dir, "rpc.sock"), "--mode", b.mode)
	python.Env = []string{"PATH=/usr/bin:/bin", "PYTHONDONTWRITEBYTECODE=1"}
	python.Stdin = bytes.NewReader(envelope)
	stdout, stderr := boundedProtocolOutput{limit: 1 << 20}, boundedProtocolOutput{limit: 1 << 20}
	python.Stdout, python.Stderr = &stdout, &stderr
	err = python.Run()
	b.stderr = stderr.String()
	if err != nil || stdout.overflow || stderr.overflow || !json.Valid(stdout.Bytes()) {
		return out, fmt.Errorf("source consumer failed: %v: %s", err, b.stderr)
	}
	b.summary = append(json.RawMessage(nil), stdout.Bytes()...)
	out.Result = ActionValue{Output: json.RawMessage(`{"source_consumer_checked":true}`)}
	return out, nil
}
