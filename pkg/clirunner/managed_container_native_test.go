//go:build linux

package clirunner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

type managedAliasNegativeFixture struct {
	*managedEngineFixture
	observed chan managedAliasNegativeObservation
	turns    atomic.Int32
}

type managedAliasNegativeObservation struct {
	rejection error
	binding   runtimeexec.Binding
	request   workflows.SessionRequest
}

func (f *managedAliasNegativeFixture) RunTurn(ctx context.Context, req workflows.SessionRequest, emit func(workflows.ProviderEvent)) (workflows.SessionResult, error) {
	f.turns.Add(1)
	state, err := providerStateDir(f.runner.Workspace, "codex", req)
	if err != nil {
		return workflows.SessionResult{}, err
	}
	config := fmt.Sprintf("model_provider = \"fixture\"\n[model_providers.fixture]\nname = \"fixture\"\nbase_url = %q\nwire_api = \"responses\"\nrequires_openai_auth = false\n", f.gatewayURL)
	if err := os.WriteFile(filepath.Join(state, "config.toml"), []byte(config), 0600); err != nil {
		return workflows.SessionResult{}, err
	}
	binding, ok := runtimeexec.BindingFrom(ctx)
	if !ok {
		return workflows.SessionResult{}, fmt.Errorf("alias control has no originating invocation")
	}
	result, err := managedFixtureRunTurn(ctx, f.runner, req, emit)
	select {
	case f.observed <- managedAliasNegativeObservation{err, binding, req}:
	default:
		return result, errors.Join(err, fmt.Errorf("alias control attempted another invocation"))
	}
	return result, err
}

func TestManagedCodexContainerRejectsMismatchedLabelAndAliasedNativeImage(t *testing.T) {
	if os.Getenv("AGENT_WORKFLOW_TEST_MANAGED_CONTAINER_IMAGE") == "" {
		t.Skip("owned current container fixture required")
	}
	identity := managedNativeFixtureIdentity(t)
	wrong := os.Getenv("AGENT_WORKFLOW_TEST_MANAGED_WRONG_LABEL_IMAGE")
	alias := os.Getenv("AGENT_WORKFLOW_TEST_MANAGED_ALIASED_IMAGE")
	if wrong == "" || alias == "" {
		t.Fatal("owned container negative image IDs required")
	}
	root := t.TempDir()
	evidence := newManagedNativeEvidence(t, root)
	var requests atomic.Int32
	gateway := httptest.NewServer(evidence.handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(500) })))
	defer gateway.Close()
	agent := Agent{Provider: "codex-app-server", Model: "gpt-5.4", Authentication: Authentication{Mode: "api-key", CredentialEnv: "MANAGED_CONTAINER_NEGATIVE_KEY"}, ManagedBuild: &ManagedBuild{Manifest: os.Getenv("AGENT_WORKFLOW_TEST_MANAGED_CODEX_MANIFEST"), Identity: identity}}
	t.Setenv("MANAGED_CONTAINER_NEGATIVE_KEY", "fake-only")
	runner := managedContainerFixtureRunner(&Runner{Workspace: root, Config: Config{Agents: map[string]Agent{"empty": agent}}})
	a := runner.Config.Agents["empty"]
	a.Execution.Image = wrong
	runner.Config.Agents["empty"] = a
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if err := runner.Preflight(ctx, []string{"empty"}); err == nil || !strings.Contains(err.Error(), "agent-workflow.managed-build") {
		t.Fatal("wrong immutable build label admitted", err)
	}
	if requests.Load() != 0 {
		t.Fatal("image label check released provider data")
	}
	a.Execution.Image = alias
	runner.Config.Agents["empty"] = a
	if err := runner.Preflight(ctx, []string{"empty"}); err != nil {
		t.Fatal("negative alias image changed unrelated prerequisite", err)
	}
	if err := ctx.Err(); err != nil {
		t.Fatal("negative image preflight deadline", err)
	}
	cancel()
	ctx, cancel = context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	store, err := workflows.OpenSQLite(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	defer evidence.finish(gateway.Close)
	run := &workflows.Run{ID: "managed-container-alias-negative", Status: workflows.RunStatusQueued, Version: 1, Jobs: map[string]workflows.JobExecution{}}
	if err = store.Admit(ctx, run, workflows.Snapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	run.Status = workflows.RunStatusRunning
	if err = store.Claim(ctx, run, workflows.RunStatusQueued); err != nil {
		t.Fatal(err)
	}
	runner.Config.NativeTaskAdmission = 2
	fixture := &managedAliasNegativeFixture{managedEngineFixture: &managedEngineFixture{runner: runner, identity: identity, gatewayURL: gateway.URL, pool: &workflows.Capacity{Slots: make(chan struct{}, 1), MaxSuspended: 2}}, observed: make(chan managedAliasNegativeObservation, 1)}
	manager := &workflows.WorkerManager{Store: store, Capacity: fixture.pool, Factory: func(context.Context, string, string, []string) (workflows.SessionRunner, []string, map[string]string, error) {
		return fixture, []string{}, nil, nil
	}}
	if err = manager.Init(ctx); err != nil {
		t.Fatal(err)
	}
	worker, err := manager.Spawn(ctx, workflows.WorkerSpec{RunID: run.ID, Role: "empty", Turns: 1})
	if err != nil {
		t.Fatal(err)
	}
	original, err := manager.Send(ctx, run.ID, worker.ID, "original-alias-negative", "must never reach the provider")
	if err != nil {
		t.Fatal(err)
	}
	service, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); manager.Serve(service) }()
	defer func() { stop(); awaitManagedServe(t, done) }()
	for ctx.Err() == nil {
		current, err := manager.Get(ctx, run.ID, worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status == workflows.RunStatusNeedsAttention {
			observationErr := ctx.Err()
			cancel()
			stop()
			awaitManagedServe(t, done)
			if observationErr != nil {
				t.Fatal("alias rejection observation deadline", observationErr)
			}
			ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			messages, err := manager.Messages(ctx, run.ID, worker.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(messages) != 1 || messages[0].ID != original.ID || messages[0].StartedAt.IsZero() || current.Remaining != 0 || requests.Load() != 0 {
				t.Fatal("unadmitted image changed original authority", current, messages, requests.Load())
			}
			select {
			case observed := <-fixture.observed:
				if fixture.turns.Load() != 1 || observed.binding.LogicalID != original.ID || observed.request.InvocationID != original.ID || observed.binding.RunID != run.ID || observed.request.RunID != run.ID || observed.binding.Generation != observed.request.Generation {
					t.Fatal("alias rejection belongs to another original invocation")
				}
				if !errors.Is(observed.rejection, process.ErrManagedContainerAlias) || !strings.Contains(current.Error, process.ErrManagedContainerAlias.Error()) || !strings.Contains(messages[0].Error, process.ErrManagedContainerAlias.Error()) {
					t.Fatal("alias did not reach actual pre-execution identity rejection", current.Error, messages[0].Error, observed.rejection)
				}
				if err := managedFixtureContainerCleanup(runtimeexec.WithBinding(ctx, observed.binding), observed.request, runner.Config.Agents["empty"]); err != nil {
					t.Fatal("alias has no verified actual owned container absence", err)
				}
			default:
				t.Fatal("alias has no joined owned invocation observation")
			}
			if err := store.CheckInvocationCleanup(ctx, run.ID); err != nil {
				t.Fatal("alias rejection left container cleanup unknown", err)
			}
			calls, err := store.ToolCalls(ctx, run.ID, false)
			if err != nil || len(calls) != 0 {
				t.Fatal("alias rejection dispatched effects", calls, err)
			}
			t.Logf("wrong-label rejected before launch; aliased native image=%s original=%s API0/effects0/Remaining0/actual container removed", alias, original.ID)
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal(fmt.Errorf("owned alias-image rejection deadline: %w", ctx.Err()))
}
