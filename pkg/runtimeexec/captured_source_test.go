package runtimeexec

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/testutil"
	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
)

func capturedSourceFixture(t *testing.T) (context.Context, *CapturedSource) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "files")
	if err := os.Mkdir(root, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0755) })
	ctx := WithBinding(t.Context(), Binding{Journal: &apiJournal{}, RunID: "run", Generation: 1, Owner: "owner", Dir: t.TempDir(), LogicalID: "original"})
	source, err := OpenCapturedSource(ctx, ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	return ctx, source
}

func TestCapturedSourceBuildRequestKeepsLegacyAndAddsOnlyFixedReadOnlyMount(t *testing.T) {
	_, source := capturedSourceFixture(t)
	opts := LaunchOptions{Policy: Policy{Mode: "container", Image: "fixture"}, Image: containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"}, Guardian: fixtureGuardian(t, "amd64"), Workspace: t.TempDir(), State: t.TempDir(), Command: []string{"original", "arguments"}}
	owner := containerapi.Owner{Name: "owned", Labels: map[string]string{"agent-workflow.token": "actual-token"}}
	lifetime := t.TempDir()
	legacy, err := BuildRequest(opts, owner, lifetime)
	if err != nil {
		t.Fatal(err)
	}
	opts.CapturedSource = source
	got, err := BuildRequest(opts, owner, lifetime)
	if err != nil {
		t.Fatal(err)
	}
	if got.Command[0] != process.ContainerSourceWorkloadGuardian || !reflect.DeepEqual(got.Command[1:], legacy.Command[1:]) {
		t.Fatalf("guardian argument layout changed: %v", got.Command)
	}
	if len(got.Mounts) != len(legacy.Mounts)+1 {
		t.Fatal(got.Mounts)
	}
	mount := got.Mounts[len(got.Mounts)-1]
	if mount.Source != source.path || mount.Target != process.CapturedSourceMount || !mount.ReadOnly {
		t.Fatal(mount)
	}
	got.Command[0] = legacy.Command[0]
	got.Mounts = got.Mounts[:len(legacy.Mounts)]
	if !reflect.DeepEqual(got, legacy) {
		t.Fatalf("unrelated launch changed: %+v vs %+v", got, legacy)
	}
	opts.CapturedSource = &CapturedSource{}
	if _, err = BuildRequest(opts, owner, lifetime); err == nil {
		t.Fatal("incomplete source handle accepted")
	}
	for _, target := range []string{process.CapturedSourceMount, process.CapturedSourceMount + "/child", "/"} {
		if ValidatePersistentStateTarget(target) == nil {
			t.Fatal("protected source target accepted", target)
		}
	}
	opts.CapturedSource = source
	opts.PersistentState = []PersistentStateMount{{Source: source.path, Target: "/custom"}}
	if _, err = BuildRequest(opts, owner, lifetime); err == nil {
		t.Fatal("source payload exposed writable through persistent state")
	}
	opts.PersistentState = nil
	opts.Workspace = source.path
	if _, err = BuildRequest(opts, owner, lifetime); err == nil {
		t.Fatal("source payload overlaps workspace")
	}
}

func TestCapturedSourceRejectsReplacementSymlinkModeCancellationAndForeignBinding(t *testing.T) {
	for _, injury := range []string{"replace", "symlink", "mode", "cancel", "owner", "generation", "run", "close"} {
		t.Run(injury, func(t *testing.T) {
			ctx, s := capturedSourceFixture(t)
			switch injury {
			case "replace", "symlink":
				if err := os.Rename(s.path, s.path+"-old"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(s.path+"-old", 0755) })
				if injury == "replace" {
					if err := os.Mkdir(s.path, 0555); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Symlink(s.path+"-old", s.path); err != nil {
					t.Fatal(err)
				}
			case "mode":
				if err := os.Chmod(s.path, 0755); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "close":
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			default:
				b, _ := BindingFrom(ctx)
				if injury == "owner" {
					b.Owner = "foreign"
				}
				if injury == "generation" {
					b.Generation++
				}
				if injury == "run" {
					b.RunID = "foreign"
				}
				ctx = WithBinding(ctx, b)
			}
			if _, err := s.pathFor(ctx); err == nil {
				t.Fatal("source injury accepted", injury)
			}
		})
	}
	if _, err := OpenCapturedSource(context.Background(), context.Background(), t.TempDir()); err == nil {
		t.Fatal("no execution binding accepted")
	}
}

func TestCapturedSourceCloseJoinsChecksAndLiveOwnerAllowsNewHooks(t *testing.T) {
	ctx, source := capturedSourceFixture(t)
	owner, cancelOwner := context.WithCancel(ctx)
	defer cancelOwner()
	oldHook, cancelHook := context.WithCancel(owner)
	opened, err := OpenCapturedSource(oldHook, owner, source.path)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	cancelHook()
	if _, err = opened.pathFor(oldHook); err == nil {
		t.Fatal("canceled current hook accepted")
	}
	// The pin is owned by the live job scope, never the old transient hook. A
	// later hook supplies another current context within that SAME live scope.
	// Independent workflow proofs remain required; no canceled owner can renew.
	newHook, cancelNewHook := context.WithCancel(owner)
	defer cancelNewHook()
	if _, err = opened.pathFor(newHook); err != nil {
		t.Fatal(err)
	}
	var joined sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		joined.Go(func() { <-start; _, _ = opened.pathFor(newHook) })
	}
	close(start)
	if err = opened.Close(); err != nil {
		t.Fatal(err)
	}
	joined.Wait()
	if _, err = opened.pathFor(ctx); err == nil {
		t.Fatal("closed descriptor handle accepted")
	}
	for _, directory := range opened.dirs {
		if _, err = directory.file.Stat(); err == nil {
			t.Fatal("source descriptor survived close")
		}
	}
}

type sourceExecRuntime struct {
	*execResultRuntime
	command []string
	creates int
}

func (r *sourceExecRuntime) ExecCreate(_ context.Context, _ string, q containerapi.ExecRequest) (string, error) {
	r.command = append([]string(nil), q.Command...)
	r.creates++
	return "command", nil
}

func TestCapturedSourceResidentExecCannotDowngradeAndRefusesClosedOrForeignSession(t *testing.T) {
	ctx, s := capturedSourceFixture(t)
	parent, err := Admit(ctx, "container-api")
	if err != nil {
		t.Fatal(err)
	}
	owner := containerapi.Owner{ID: "parent", Name: "owned", Labels: map[string]string{"token": "retained"}, Selection: &containerapi.Selection{Identity: "runtime"}}
	r := &sourceExecRuntime{execResultRuntime: &execResultRuntime{owner: owner}}
	session := &ContainerSession{Runtime: r, Invocation: parent, Owner: owner, capturedSource: s}
	if _, err = session.Exec(ctx, containerapi.ExecRequest{Command: []string{"original-command"}, Env: []string{"AGENT_WORKFLOW_SOURCE=false"}}, containerapi.Streams{}); err != nil {
		t.Fatal(err)
	}
	if len(r.command) != 6 || r.command[0] != MountedGuardian || r.command[1] != process.ContainerSourceExecGuardian || r.command[3] == "" || r.command[4] != "--" || r.command[5] != "original-command" {
		t.Fatal(r.command)
	}
	b, _ := BindingFrom(ctx)
	b.Owner = "foreign"
	if _, err = session.Exec(WithBinding(ctx, b), containerapi.ExecRequest{}, containerapi.Streams{}); err == nil {
		t.Fatal("foreign owner reused source session")
	}
	session.sourceClosed.Store(true)
	if _, err = session.Exec(ctx, containerapi.ExecRequest{}, containerapi.Streams{}); err == nil {
		t.Fatal("closed source session reused")
	}
	if r.creates != 1 {
		t.Fatal("refusal reached runtime", r.creates)
	}
}

func TestCapturedSourcePostCreateInjuryCleansWithoutStarting(t *testing.T) {
	ctx, source := capturedSourceFixture(t)
	var mu sync.Mutex
	var object *containerapi.Object
	removed, started := false, false
	socket := filepath.Join(testutil.SocketDir(t), "api.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/v1.56")
		if p == "/_ping" {
			w.Header().Set("API-Version", "1.56")
			return
		}
		if p == "/info" {
			fmt.Fprint(w, `{"ID":"fixture-daemon"}`)
			return
		}
		if strings.HasPrefix(p, "/images/") {
			fmt.Fprintf(w, `{"Id":%q,"Os":"linux","Architecture":"amd64","Config":{}}`, "sha256:"+strings.Repeat("a", 64))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case p == "/containers/create":
			var q struct {
				Labels     map[string]string
				Cmd        []string
				HostConfig struct {
					Mounts []struct {
						Source, Target string
						ReadOnly       bool
					}
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Error(err)
			}
			if len(q.Cmd) == 0 || q.Cmd[0] != process.ContainerSourceWorkloadGuardian {
				t.Error("source-aware mode missing", q.Cmd)
			}
			found := false
			for _, mount := range q.HostConfig.Mounts {
				if mount.Source == source.path && mount.Target == process.CapturedSourceMount && mount.ReadOnly {
					found = true
				}
			}
			if !found {
				t.Error("fixed readonly source mount missing", q.HostConfig.Mounts)
			}
			object = &containerapi.Object{ID: strings.Repeat("b", 64), Name: r.URL.Query().Get("name"), Labels: q.Labels}
			if err := os.Chmod(source.path, 0755); err != nil {
				t.Error(err)
			}
			fmt.Fprintf(w, `{"Id":%q}`, object.ID)
		case r.Method == "DELETE":
			object = nil
			removed = true
			w.WriteHeader(204)
		case strings.HasSuffix(p, "/json"):
			if object == nil {
				http.Error(w, "absent", 404)
				return
			}
			fmt.Fprintf(w, `{"Id":%q,"Name":%q,"Config":{"Labels":`, object.ID, "/"+object.Name)
			_ = json.NewEncoder(w).Encode(object.Labels)
			fmt.Fprint(w, `},"State":{"Running":false}}`)
		case strings.HasSuffix(p, "/start"):
			started = true
			t.Error("injured source reached start")
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected runtime request %s %s", r.Method, p)
			http.Error(w, "unexpected", 500)
		}
	})}
	go server.Serve(listener)
	defer server.Close()
	b, _ := BindingFrom(ctx)
	opts := LaunchOptions{Policy: Policy{Mode: "container", Image: "fixture"}, Selection: containerapi.Selection{Transport: containerapi.DockerSDK, Endpoint: "unix://" + socket, Identity: "fixture-daemon"}, Image: containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"}, Guardian: fixtureGuardian(t, "amd64"), Workspace: t.TempDir(), State: b.Dir, Root: t.TempDir(), Command: []string{"must-not-run"}, CapturedSource: source}
	if _, err = LaunchContainer(ctx, opts); err == nil {
		t.Fatal("post-create source injury accepted")
	}
	mu.Lock()
	defer mu.Unlock()
	if object != nil || !removed || started {
		t.Fatalf("source injury cleanup incomplete: object=%v removed=%v started=%v", object, removed, started)
	}
}

func TestCapturedSourceWorkspaceExceptionRequiresWholeActualEngineMask(t *testing.T) {
	for _, shape := range []string{"masked", "collapsed-mask", "missing-engine", "foreign-engine", "source-is-engine", "source-outside-engine", "source-parent-workspace", "state-overlap", "actions-overlap"} {
		t.Run(shape, func(t *testing.T) {
			workspace := t.TempDir()
			engine := filepath.Join(workspace, ".agent-workflow")
			if shape == "collapsed-mask" {
				engine = filepath.Join(engine, "nested")
			}
			root := filepath.Join(engine, "assets", "bundle", "files")
			if shape == "source-outside-engine" {
				root = filepath.Join(workspace, "unhidden", "files")
			}
			if err := os.MkdirAll(root, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(engine, 0755); err != nil {
				t.Fatal(err)
			}
			if shape == "source-parent-workspace" {
				if err := os.Mkdir(filepath.Join(root, "nested-workspace"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(root, 0555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(root, 0755) })
			ctx := WithBinding(t.Context(), Binding{Journal: &apiJournal{}, RunID: "run", Generation: 1, Owner: "owner", Dir: engine})
			source, err := OpenCapturedSource(ctx, ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			opts := LaunchOptions{Policy: Policy{Mode: "container", Image: "fixture"}, Image: containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"}, Guardian: fixtureGuardian(t, "amd64"), Workspace: workspace, State: t.TempDir(), EngineState: engine, CapturedSource: source}
			switch shape {
			case "missing-engine":
				opts.EngineState = ""
			case "foreign-engine":
				opts.EngineState = t.TempDir()
			case "source-is-engine":
				opts.EngineState = root
			case "source-parent-workspace":
				opts.Workspace = filepath.Join(root, "nested-workspace")
			case "state-overlap":
				opts.State = filepath.Dir(root)
			case "actions-overlap":
				opts.Actions = filepath.Dir(root)
			}
			owner := containerapi.Owner{Name: "owned", Labels: map[string]string{"agent-workflow.token": "token"}}
			q, err := BuildRequest(opts, owner, t.TempDir())
			if shape != "masked" && shape != "collapsed-mask" {
				if err == nil {
					t.Fatal("overbroad workspace exception", shape)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(q.PrivatePaths, []string{"/workspace/.agent-workflow"}) {
				t.Fatal("whole engine state not masked", q.PrivatePaths)
			}
			for _, m := range q.Mounts {
				if m.Target == process.CapturedSourceMount {
					if m.Source != root || !m.ReadOnly {
						t.Fatal(m)
					}
				} else if m.Source == engine {
					t.Fatal("whole engine parent mounted")
				}
			}
		})
	}
}
