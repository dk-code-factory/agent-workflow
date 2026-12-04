package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/clirunner"
	"github.com/dk-code-factory/agent-workflow/pkg/controller"
	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type cliRoundTripFunc func(*http.Request) (*http.Response, error)

func (f cliRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMCPIdentifiersCannotChangeControllerRoutes(t *testing.T) {
	requests := 0
	api := &controller.Client{HTTP: &http.Client{Transport: cliRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
	})}}
	left, right := mcp.NewInMemoryTransports()
	server, err := newMCPServer(api).Connect(t.Context(), right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "route-fixture", Version: "1"}, nil).Connect(t.Context(), left, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools := []struct {
		name   string
		fields []string
	}{
		{"run_usage", []string{"id"}}, {"run_status", []string{"id"}}, {"run_events", []string{"id"}}, {"run_cancel", []string{"id"}}, {"run_resume", []string{"id"}}, {"run_wait", []string{"id"}},
		{"artifact_get", []string{"id", "artifact_id"}}, {"artifact_list", []string{"id"}},
		{"worker_spawn", []string{"run_id"}}, {"worker_send", []string{"run_id", "worker_id"}}, {"worker_wait", []string{"run_id", "worker_id"}}, {"worker_interrupt", []string{"run_id", "worker_id"}}, {"worker_close", []string{"run_id", "worker_id"}}, {"worker_status", []string{"run_id", "worker_id"}},
	}
	for _, tool := range tools {
		for _, field := range tool.fields {
			for _, id := range []string{"run/resume?retry_uncertain=true#", "run%2fresume", "../run", "run?x=y", "run#fragment", "", strings.Repeat("a", 257)} {
				t.Run(tool.name+"/"+field+"/"+id[:min(len(id), 24)], func(t *testing.T) {
					args := map[string]any{}
					for _, name := range tool.fields {
						args[name] = "valid-id"
					}
					if tool.name == "worker_send" {
						args["request_id"] = "request"
						args["prompt"] = "fixture"
					}
					if tool.name == "worker_spawn" {
						args["role"] = "fixture"
					}
					args[field] = id
					result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool.name, Arguments: args})
					encoded, _ := json.Marshal(result)
					if err != nil || result == nil || !result.IsError || !strings.Contains(string(encoded), "invalid durable identifier") {
						t.Fatal("identifier did not reach its validation boundary", string(encoded), err)
					}
				})
			}
		}
	}
	if requests != 0 {
		t.Fatal("invalid identifier reached controller transport", requests)
	}
	if err := validateMCPIDs("run_123-abc", "attempt.stdout"); err != nil {
		t.Fatal("valid durable identifier rejected", err)
	}
}

type finalLogStore struct {
	terminal     bool
	loads, reads int
}

func (s *finalLogStore) Load(context.Context, string) (*workflows.Run, workflows.Snapshot, error) {
	s.loads++
	status := workflows.RunStatusRunning
	if s.terminal {
		status = workflows.RunStatusSucceeded
	}
	return &workflows.Run{Status: status}, workflows.Snapshot{}, nil
}
func (s *finalLogStore) Events(_ context.Context, _ string, after int64) ([]workflows.Event, error) {
	s.reads++
	if s.reads == 1 {
		s.terminal = true
		return []workflows.Event{{Sequence: 1, Type: "started"}}, nil
	}
	if after == 1 {
		return []workflows.Event{{Sequence: 2, Type: "finished"}}, nil
	}
	return nil, fmt.Errorf("unexpected cursor %d", after)
}
func TestFollowingLogsReadsAfterObservingTerminalStatus(t *testing.T) {
	store := &finalLogStore{}
	var out bytes.Buffer
	if err := writeRunLogs(t.Context(), store, "run", 0, true, &out); err != nil {
		t.Fatal(err)
	}
	if store.reads != 2 || !strings.Contains(out.String(), `"type":"finished"`) {
		t.Fatal("final committed event omitted", out.String(), store)
	}
	store = &finalLogStore{}
	out.Reset()
	if err := writeRunLogs(t.Context(), store, "run", 0, false, &out); err != nil || store.loads != 0 || store.reads != 1 {
		t.Fatal("non-follow logs changed", store, err)
	}
}

func TestControllerStartupPollChecksWinningConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agents.yml")
	if err := os.WriteFile(path, []byte("controller: {max-queued: 17}\nagents: {codex: {provider: codex-app-server, command: fixture, model: fixture, authentication: {mode: api-key, credential-env: FIXTURE_ONLY}}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := clirunner.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cfg)
	hash := sha256.Sum256(raw)
	for _, mode := range []string{"matching", "roles-mismatch", "parallel-mismatch", "retained"} {
		t.Run(mode, func(t *testing.T) {
			health := controllerHealth{RolesHash: hex.EncodeToString(hash[:]), Parallel: 4}
			if mode == "roles-mismatch" || mode == "retained" {
				health.RolesHash = "foreign"
			}
			if mode == "parallel-mismatch" {
				health.Parallel = 8
			}
			calls := 0
			api := &controller.Client{HTTP: &http.Client{Transport: cliRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return nil, errors.New("winning controller not ready")
				}
				body, _ := json.Marshal(health)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
			})}}
			var retained []string
			if mode == "retained" {
				retained = []string{"admitted-run"}
			}
			err := waitForController(t.Context(), api, path, 4, retained...)
			reject := strings.Contains(mode, "mismatch")
			if (err != nil) != reject || calls != 2 {
				t.Fatal("startup accepted incompatible winner", mode, err, calls)
			}
		})
	}
}
