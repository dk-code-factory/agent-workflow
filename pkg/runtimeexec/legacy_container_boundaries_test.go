package runtimeexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/testutil"
	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

func TestLegacyContainerMasksControllerStateAliases(t *testing.T) {
	for _, fixture := range []struct {
		runtime  string
		writable bool
	}{{"", false}, {"", true}, {"podman", false}, {"podman", true}, {"docker", false}, {"docker", true}} {
		t.Run(fmt.Sprintf("%s/writable=%v", fixture.runtime, fixture.writable), func(t *testing.T) {
			writable := fixture.writable
			workspace := t.TempDir()
			engine := filepath.Join(workspace, "custom-control")
			state := filepath.Join(engine, "providers", "current")
			lifetime := filepath.Join(engine, "invocations", "current")
			for _, path := range []string{state, lifetime, filepath.Join(workspace, ".agent-workflow")} {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			alias := filepath.Join(t.TempDir(), "workspace")
			if err := os.Symlink(workspace, alias); err != nil {
				t.Fatal(err)
			}
			options := ContainerOptions{Workspace: alias, State: state, EngineState: engine}
			args, err := BuildContainer(exec.Command("echo", "fixture"), Policy{Mode: "container", Runtime: fixture.runtime, Image: "fixture", Writable: writable}, options, containerapi.Owner{}, lifetime)
			if err != nil {
				t.Fatal(err)
			}
			masks := map[string]bool{}
			for index, arg := range args {
				if arg == "--tmpfs" && index+1 < len(args) {
					masks[args[index+1]] = true
				}
			}
			for _, path := range []string{"/workspace/.agent-workflow", "/workspace/custom-control"} {
				mask := path + ":ro,nosuid,nodev,noexec,size=4096,mode=000"
				if fixture.runtime != "docker" {
					mask += ",notmpcopyup"
				}
				if !masks[mask] {
					t.Fatalf("controller state alias exposed with writable=%v: %q", writable, args)
				}
			}
			for mask := range masks {
				if strings.HasPrefix(mask, "/workspace/custom-control/") {
					t.Fatal("redundant nested mask", mask)
				}
			}
			for _, target := range []string{"/state", "/engine-lifetime"} {
				found := false
				for _, arg := range args {
					if strings.Contains(arg, ",dst="+target) {
						found = true
					}
				}
				if !found {
					t.Fatal("owned private bind missing", target)
				}
			}
			options.EngineState = workspace
			if _, err = BuildContainer(exec.Command("echo"), Policy{Mode: "container", Image: "fixture"}, options, containerapi.Owner{}, lifetime); err == nil {
				t.Fatal("controller root accepted as workload workspace")
			}
		})
	}
}

func TestCreatedContainerIsReconciledWhenSupervisorPreparationFails(t *testing.T) {
	for _, failRemoval := range []bool{false, true} {
		t.Run(fmt.Sprint(failRemoval), func(t *testing.T) {
			socket := filepath.Join(testutil.SocketDir(t), "runtime.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			exists, blocked := true, failRemoval
			labels := map[string]string{"agent-workflow.token": "owned-token"}
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := strings.TrimPrefix(r.URL.Path, "/v1.56")
				switch path {
				case "/_ping":
					w.Header().Set("API-Version", "1.56")
					return
				case "/info":
					fmt.Fprint(w, `{"ID":"fixture-daemon"}`)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == "DELETE":
					if blocked {
						http.Error(w, "fixture removal failed", 500)
					} else {
						exists = false
						w.WriteHeader(204)
					}
				case strings.HasSuffix(path, "/json"):
					if !exists {
						http.Error(w, "not found", 404)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": strings.Repeat("b", 64), "Name": "/owned-container", "Config": map[string]any{"Labels": labels}, "State": map[string]any{"Running": false}})
				default:
					http.Error(w, "unexpected fixture request", 404)
				}
			})}
			go server.Serve(listener)
			defer server.Close()
			journal := &networkPreparationJournal{}
			ctx := WithBinding(context.Background(), Binding{Journal: journal, Dir: t.TempDir(), RunID: "run", Owner: "owner", Generation: 1, LogicalID: "message"})
			invocation, err := Admit(ctx, "container")
			if err != nil {
				t.Fatal(err)
			}
			invocation.Record.Container = &containerapi.Owner{Selection: &containerapi.Selection{Transport: containerapi.DockerSDK, Endpoint: "unix://" + socket, Identity: "fixture-daemon"}, Name: "owned-container", ID: strings.Repeat("b", 64), Labels: labels}
			if err = invocation.Save(ctx, "created"); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("unused-workload")
			// An invalid inherited descriptor fails real guardian setup before launch,
			// after the owned container has already been durably created.
			stop, err := invocation.superviseDescriptors(ctx, cmd, nil, []int{-1})
			if err == nil || stop != nil || cmd.Process != nil {
				t.Fatal("supervisor failure not reached", err)
			}
			mu.Lock()
			remaining := exists
			mu.Unlock()
			if failRemoval {
				if !errors.Is(err, process.ErrCleanup) || journal.record.State != "uncertain" || !remaining {
					t.Fatal("failed removal lost recovery receipt", journal.record, err)
				}
				mu.Lock()
				blocked = false
				mu.Unlock()
				updated, err := Reconcile(ctx, journal.record)
				if err != nil || updated.State != "cleaned" {
					t.Fatal("retained invocation did not recover", updated, err)
				}
			} else if remaining || journal.record.State != "cleaned" {
				t.Fatal("created object orphaned as cleaned", remaining, journal.record, err)
			}
		})
	}
}
