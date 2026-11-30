//go:build linux

package clirunner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

// Container evidence uses the same public Runner and the same httptest handlers.
// The image's test-only loopback relay forwards through one socket in the already
// mounted private provider state. No host network or external API is available.
func managedContainerFixtureRunner(r *Runner) *Runner {
	image := os.Getenv("AGENT_WORKFLOW_TEST_MANAGED_CONTAINER_IMAGE")
	if image == "" {
		return r
	}
	for name, a := range r.Config.Agents {
		a.Execution = Execution{Mode: "container", Image: image, Runtime: os.Getenv("AGENT_WORKFLOW_CONTAINER_RUNTIME"), NetworkMode: "none"}
		r.Config.Agents[name] = a
	}
	return r
}

var fixtureBaseURL = regexp.MustCompile(`(?m)^base_url = "([^"]+)"$`)
var containerEvidenceMu sync.Mutex
var managedContainerBindings sync.Map

func managedFixtureRunTurn(ctx context.Context, r *Runner, req workflows.SessionRequest, emit func(workflows.ProviderEvent)) (result workflows.SessionResult, returned error) {
	defer func() {
		returned = errors.Join(returned, captureManagedNativeTurn(ctx, r, req, result, returned))
	}()
	if os.Getenv("AGENT_WORKFLOW_TEST_MANAGED_CONTAINER_IMAGE") == "" {
		return r.RunTurn(ctx, req, emit)
	}
	agent := r.Config.Agents[req.AgentID]
	if agent.Execution.Mode != "container" {
		return result, fmt.Errorf("container fixture did not retain container execution before admission")
	}
	provider := "claude"
	if agent.Provider == "codex-app-server" {
		provider = "codex"
	}
	state, err := providerStateDir(r.Workspace, provider, req)
	if err != nil {
		return result, err
	}
	if provider == "claude" && strings.HasSuffix(agent.Bridge, "terminal-wait.mjs") {
		if err := os.WriteFile(filepath.Join(state, "fixture-terminal-wait"), []byte("owned cancelled-cleanup control"), 0600); err != nil {
			return result, err
		}
	}
	endpoint := agent.Authentication.Endpoint
	var config []byte
	if provider == "codex" {
		config, err = os.ReadFile(filepath.Join(state, "config.toml"))
		if err != nil {
			return result, err
		}
		match := fixtureBaseURL.FindSubmatch(config)
		if len(match) != 2 {
			return result, fmt.Errorf("container fixture requires its explicit fake Codex endpoint")
		}
		endpoint = string(match[1])
	}
	target, err := url.Parse(endpoint)
	if err != nil || target.Scheme != "http" || !net.ParseIP(target.Hostname()).IsLoopback() || target.User != nil {
		return result, fmt.Errorf("container fixture refuses nonloopback gateway")
	}
	directory, err := os.Open(state)
	if err != nil {
		return result, err
	}
	defer directory.Close()
	// AF_UNIX resolves the socket inode through this short alias; the provider
	// sees that same inode at /state/fixture-gateway.sock in its own mount namespace.
	socket := fmt.Sprintf("/proc/self/fd/%d/fixture-gateway.sock", directory.Fd())
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return result, err
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }
	server := &http.Server{Handler: proxy, ReadHeaderTimeout: 5 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	defer func() {
		closeErr := server.Close()
		select {
		case err := <-served:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				returned = errors.Join(returned, err)
			}
		case <-time.After(5 * time.Second):
			returned = errors.Join(returned, fmt.Errorf("owned fixture relay did not join"))
		}
		returned = errors.Join(returned, closeErr)
	}()
	cfg := r.Config
	cfg.Agents = make(map[string]Agent, len(r.Config.Agents))
	for name, a := range r.Config.Agents {
		cfg.Agents[name] = a
	}
	const local = "http://127.0.0.1:44135"
	if provider == "codex" {
		rewritten := strings.Replace(string(config), endpoint, local, 1)
		if err = os.WriteFile(filepath.Join(state, "config.toml"), []byte(rewritten), 0600); err != nil {
			return result, err
		}
		defer func() {
			returned = errors.Join(returned, os.WriteFile(filepath.Join(state, "config.toml"), config, 0600))
		}()
	} else {
		agent.Authentication.Endpoint = local
		cfg.Agents[req.AgentID] = agent
	}
	binding, ok := runtimeexec.BindingFrom(ctx)
	if !ok {
		return result, fmt.Errorf("container fixture has no durable runtime binding")
	}
	managedContainerBindings.Store(state, binding)
	defer managedContainerBindings.Delete(state)
	result, returned = (&Runner{Workspace: r.Workspace, Config: cfg}).RunTurn(ctx, req, emit)
	returned = errors.Join(returned, managedFixtureContainerCleanup(ctx, req, agent))
	return result, returned
}

func managedFixtureContainerCleanup(ctx context.Context, req workflows.SessionRequest, agent Agent) error {
	binding, ok := runtimeexec.BindingFrom(ctx)
	if !ok || binding.RunID != req.RunID || binding.LogicalID == "" {
		return fmt.Errorf("container fixture lost its originating runtime journal")
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	records, err := managedContainerRuntimeRecords(check, binding)
	if err != nil {
		return err
	}
	records, err = managedFixtureOwnedContainers(check, binding, records, containerapi.Inspect)
	if err != nil {
		return err
	}
	for _, record := range records {
		evidence := map[string]any{"provider": agent.Provider, "native_session_id": req.SessionID, "image": agent.Execution.Image, "container_id": record.Container.ID, "container_name": record.Container.Name, "logical_invocation": record.LogicalID, "cleanup_state": record.State, "actual_container_absent": true}
		if agent.ManagedBuild != nil {
			evidence["build_id"] = agent.ManagedBuild.Identity.BuildID
			evidence["binary_sha256"] = agent.ManagedBuild.Identity.BinarySHA256
		}
		raw, _ := json.Marshal(evidence)
		containerEvidenceMu.Lock()
		fmt.Fprintf(os.Stderr, "managed-container-evidence=%s\n", raw)
		if path := os.Getenv("AGENT_WORKFLOW_CONTAINER_EVIDENCE"); path != "" {
			file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err == nil {
				_, err = file.Write(append(raw, '\n'))
				closeErr := file.Close()
				err = errors.Join(err, closeErr)
			}
			if err != nil {
				containerEvidenceMu.Unlock()
				return err
			}
		}
		containerEvidenceMu.Unlock()
	}
	return nil
}

func managedFixtureOwnedContainers(check context.Context, binding runtimeexec.Binding, records []runtimeexec.Record, inspect func(context.Context, containerapi.Owner) (string, bool, error)) ([]runtimeexec.Record, error) {
	var owned []runtimeexec.Record
	for _, record := range records {
		if record.LogicalID != binding.LogicalID || record.Container == nil {
			continue
		}
		// Earlier generations were individually reconciled before restart. They
		// cannot provide current evidence; uncleared or foreign rows still fail.
		if binding.RunID != "" && binding.LogicalID != "" && record.RunID == binding.RunID && record.Generation > 0 && record.Generation < binding.Generation && record.Kind == "container" && record.State == "cleaned" {
			continue
		}
		owner := record.Container
		if binding.RunID == "" || binding.LogicalID == "" || record.RunID != binding.RunID || record.Generation != binding.Generation || record.Kind != "container" || record.ID == "" || len(record.Token) != 32 || strings.Trim(record.Token, "0123456789abcdef") != "" || len(owner.ID) != 64 || strings.Trim(owner.ID, "0123456789abcdef") != "" || owner.Name != "agent-workflow-"+record.ID || owner.Identity == "" {
			return nil, fmt.Errorf("fixture container record has no exact current owner")
		}
		if owner.Labels["agent-workflow.managed"] != "true" || owner.Labels["agent-workflow.run"] != binding.RunID || owner.Labels["agent-workflow.invocation"] != record.ID || owner.Labels["agent-workflow.generation"] != strconv.FormatInt(binding.Generation, 10) || owner.Labels["agent-workflow.token"] != record.Token {
			return nil, fmt.Errorf("fixture container ownership labels differ from current invocation")
		}
		if record.State != "cleaned" {
			return nil, fmt.Errorf("owned container cleanup is %s", record.State)
		}
		if _, exists, err := inspect(check, *owner); err != nil || exists {
			return nil, fmt.Errorf("actual owned container absence unconfirmed: exists=%v error=%v", exists, err)
		}
		owned = append(owned, record)
	}
	if len(owned) == 0 {
		return nil, fmt.Errorf("fixture performed no actual owned container invocation")
	}
	return owned, nil
}

func managedContainerRuntimeRecords(check context.Context, binding runtimeexec.Binding) ([]runtimeexec.Record, error) {
	// Worker journals deliberately expose only fenced writes. Inspect the owned
	// fixture database read-only instead of widening that production interface.
	database, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(binding.Dir, "state.db"))+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer database.Close()
	rows, err := database.QueryContext(check, "SELECT record FROM invocations WHERE run_id=? ORDER BY updated,id LIMIT 101", binding.RunID)
	if err != nil {
		return nil, err
	}
	var records []runtimeexec.Record
	for rows.Next() {
		var raw []byte
		var record runtimeexec.Record
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			rows.Close()
			return nil, err
		}
		records = append(records, record)
	}
	readErr := errors.Join(rows.Err(), rows.Close())
	if readErr != nil {
		return nil, readErr
	}
	if len(records) > 100 {
		return nil, fmt.Errorf("container fixture invocation inventory exceeds its bound")
	}

	return records, nil
}

// Cut only the exact current owned container after the original source seal and
// effects. Killing PID 1 ends its native namespace; no persisted host PID is used.
func killOwnedManagedContainerFixture(t *testing.T, identity *ManagedCodexBuildIdentity, state string) int {
	t.Helper()
	raw, ok := managedContainerBindings.Load(state)
	if !ok {
		t.Fatal("owned container fixture binding unavailable")
	}
	binding := raw.(runtimeexec.Binding)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	records, err := managedContainerRuntimeRecords(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.LogicalID != binding.LogicalID || record.Container == nil {
			continue
		}
		owner := *record.Container
		if _, exists, err := containerapi.Inspect(ctx, owner); err != nil || !exists {
			t.Fatal("original owned container unavailable", exists, err)
		}
		if _, err := containerapi.OutputAt(ctx, owner.Runtime, owner.Network, "kill", "--signal", "KILL", owner.ID); err != nil {
			t.Fatal(err)
		}
		for ctx.Err() == nil {
			running, err := managedFixtureContainerRunning(ctx, owner)
			if err != nil {
				t.Fatal("container loss remains unknown", err)
			}
			if !running {
				t.Logf("original container-loss=%s source-build=%s binary=%s verified-stopped=true", owner.ID, identity.BuildID, identity.BinarySHA256)
				return 0
			}
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatal("owned container loss deadline", ctx.Err())
	}
	t.Fatal("original owned container not found")
	return 0
}

// Removal can race Running's final state query after its ownership inspection.
// Only a fresh exact-owner absence proof resolves that failed query as stopped.
func managedFixtureContainerRunning(check context.Context, owner containerapi.Owner) (bool, error) {
	running, err := containerapi.Running(check, owner)
	if err == nil {
		return running, nil
	}
	_, exists, inspectErr := containerapi.Inspect(check, owner)
	if inspectErr == nil && !exists {
		return false, nil
	}
	return false, errors.Join(err, inspectErr)
}
