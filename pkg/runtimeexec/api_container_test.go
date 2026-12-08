package runtimeexec

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/dk-code-factory/agent-workflow/internal/testutil"
	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

func fixtureGuardian(t *testing.T, architecture string) GuardianAsset {
	t.Helper()
	dir := t.TempDir()
	data := make([]byte, 64)
	copy(data, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(data[16:], 2)
	machine := uint16(62)
	if architecture == "arm64" {
		machine = 183
	}
	binary.LittleEndian.PutUint16(data[18:], machine)
	binary.LittleEndian.PutUint32(data[20:], 1)
	binary.LittleEndian.PutUint16(data[52:], 64)
	path := filepath.Join(dir, "linux-"+architecture)
	if err := os.WriteFile(path, data, 0755); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(data)
	return GuardianAsset{Path: path, SHA256: hex.EncodeToString(hash[:]), Platform: "linux/" + architecture}
}
func TestGuardianSelectionUsesImagePlatformAndVerifiesRetainedBytes(t *testing.T) {
	g := fixtureGuardian(t, "arm64")
	dir := filepath.Dir(g.Path)
	data, _ := json.Marshal(map[string]string{"linux-arm64": g.SHA256})
	if err := os.WriteFile(filepath.Join(dir, "checksums.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := GuardianFor(dir, containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "arm64"})
	if err != nil || got != g {
		t.Fatalf("%+v %v", got, err)
	}
	wrong := g
	wrong.Platform = "linux/amd64"
	if err = wrong.Verify(); err == nil {
		t.Fatal("platform swap accepted")
	}
	if err = os.WriteFile(g.Path, []byte("corruption"), 0755); err != nil {
		t.Fatal(err)
	}
	if err = g.Verify(); err == nil {
		t.Fatal("corruption accepted")
	}
}

func TestBuildRequestRequiresGuardianForAdmittedImagePlatform(t *testing.T) {
	for _, imageArch := range []string{"amd64", "arm64"} {
		for _, guardianArch := range []string{"amd64", "arm64"} {
			t.Run(imageArch+"-image/"+guardianArch+"-guardian", func(t *testing.T) {
				options := LaunchOptions{
					Policy:    Policy{Mode: "container", Image: "fixture"},
					Image:     containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: imageArch},
					Guardian:  fixtureGuardian(t, guardianArch),
					Workspace: t.TempDir(),
					State:     t.TempDir(),
				}
				owner := containerapi.Owner{Name: "owned", Labels: map[string]string{"agent-workflow.token": "token"}}
				_, err := BuildRequest(options, owner, t.TempDir())
				if imageArch == guardianArch {
					if err != nil {
						t.Fatalf("matching guardian rejected: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "guardian platform") {
					t.Fatalf("expected guardian platform mismatch, got %v", err)
				}
			})
		}
	}
}

func TestBuildRequestMountsOnlyTaskStateRPCDirectoryReadOnly(t *testing.T) {
	dir := testutil.SocketDir(t)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "rpc.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	opts := LaunchOptions{
		Policy:   Policy{Mode: "container", Image: "fixture"},
		Image:    containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"},
		Guardian: fixtureGuardian(t, "amd64"), Workspace: t.TempDir(), State: t.TempDir(), TaskStateDir: dir,
	}
	owner := containerapi.Owner{Name: "owned", Labels: map[string]string{"agent-workflow.token": "token"}}
	q, err := BuildRequest(opts, owner, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, mount := range q.Mounts {
		if mount.Target == "/engine-task-state" {
			found = true
			if !mount.ReadOnly || mount.Source != dir {
				t.Fatalf("unsafe task-state mount: %+v", mount)
			}
		}
	}
	if !found {
		t.Fatal("missing scoped socket mount")
	}
	if err = os.WriteFile(filepath.Join(dir, "state.db"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = BuildRequest(opts, owner, t.TempDir()); err == nil {
		t.Fatal("socket directory with unrelated state was exposed")
	}
	if err = os.Remove(filepath.Join(dir, "state.db")); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err = BuildRequest(opts, owner, t.TempDir()); err == nil {
		t.Fatal("writable socket directory was exposed")
	}
}

type apiJournal struct {
	mu          sync.Mutex
	records     []Record
	failCreated bool
	update      func(context.Context, Record) error
}

func (j *apiJournal) AdmitInvocation(_ context.Context, r Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.records = append(j.records, r)
	return nil
}
func (j *apiJournal) UpdateInvocation(ctx context.Context, r Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.records = append(j.records, r)
	if j.update != nil {
		if err := j.update(ctx, r); err != nil {
			return err
		}
	}
	if j.failCreated && r.State == "created" {
		return errors.New("lost journal commit")
	}
	return nil
}

func TestAPILaunchJournalsIntentAndIDBeforeWorkloadAndCleansFailures(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("host guardian platform")
	}
	for _, failure := range []string{"", "create-response", "created-commit", "missing-root", "intent-commit", "canceled-intent", "cleanup-commit"} {
		t.Run(failure, func(t *testing.T) {
			journal := &apiJournal{failCreated: failure == "created-commit"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			intentErr, cleanupErr := errors.New("lost intent commit"), errors.New("lost cleanup commit")
			journal.update = func(ctx context.Context, record Record) error {
				if record.State == "intent" {
					switch failure {
					case "intent-commit":
						return intentErr
					case "canceled-intent":
						cancel()
						return ctx.Err()
					}
				}
				if record.State == "cleaned" {
					if err := ctx.Err(); err != nil {
						t.Errorf("cleanup inherited canceled context: %v", err)
					}
					if failure == "cleanup-commit" {
						return cleanupErr
					}
				}
				return nil
			}
			var mu sync.Mutex
			var object *containerapi.Object
			var started bool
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
					journal.mu.Lock()
					last := journal.records[len(journal.records)-1]
					journal.mu.Unlock()
					if last.State != "intent" || last.Container == nil || last.Container.ID != "" {
						t.Error("create before durable intent")
					}
					var q struct{ Labels map[string]string }
					if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
						t.Error(err)
					}
					object = &containerapi.Object{ID: strings.Repeat("b", 64), Name: r.URL.Query().Get("name"), Labels: q.Labels}
					if failure == "create-response" {
						http.Error(w, "response lost", 500)
						return
					}
					fmt.Fprintf(w, `{"Id":%q}`, object.ID)
				case r.Method == "DELETE":
					object = nil
					w.WriteHeader(204)
				case strings.HasSuffix(p, "/json"):
					if object == nil {
						http.Error(w, "not found", 404)
						return
					}
					fmt.Fprintf(w, `{"Id":%q,"Name":%q,"Config":{"Labels":`, object.ID, "/"+object.Name)
					_ = json.NewEncoder(w).Encode(object.Labels)
					fmt.Fprint(w, `},"State":{"Running":false}}`)
				case strings.HasSuffix(p, "/start"):
					started = true
					t.Error("workload started during inert creation")
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected %s %s", r.Method, p)
					http.Error(w, "unexpected", 500)
				}
			})}
			go server.Serve(listener)
			defer server.Close()
			dir := t.TempDir()
			state := filepath.Join(dir, "state")
			if err = os.MkdirAll(filepath.Join(state, "home"), 0700); err != nil {
				t.Fatal(err)
			}
			ctx = WithBinding(ctx, Binding{Journal: journal, Dir: state, RunID: "run", Generation: 1, Owner: "owner", LogicalID: "step"})
			o := LaunchOptions{Policy: Policy{Mode: "container", Image: "fixture"}, Selection: containerapi.Selection{Transport: containerapi.DockerSDK, Endpoint: "unix://" + socket, Identity: "fixture-daemon"}, Image: containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"}, Guardian: fixtureGuardian(t, "amd64"), Workspace: dir, State: state, Root: dir, Command: []string{"echo", "ready"}}
			if failure == "missing-root" || failure == "cleanup-commit" {
				o.Root = filepath.Join(dir, "missing")
			}
			session, err := LaunchContainer(ctx, o)
			if failure == "" {
				if err != nil {
					t.Fatal(err)
				}
				if session.Owner.ID == "" {
					t.Fatal("missing retained ID")
				}
				if err = session.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("failure accepted")
			}
			switch failure {
			case "intent-commit":
				if !errors.Is(err, intentErr) {
					t.Fatal("lost intent failure", err)
				}
			case "canceled-intent":
				if !errors.Is(err, context.Canceled) {
					t.Fatal("lost cancellation", err)
				}
			case "missing-root", "cleanup-commit":
				if !errors.Is(err, os.ErrNotExist) || failure == "cleanup-commit" && !errors.Is(err, cleanupErr) {
					t.Fatal("lost preparation or cleanup failure", err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if object != nil || started {
				t.Fatal("container leaked or workload launched")
			}
			journal.mu.Lock()
			defer journal.mu.Unlock()
			if journal.records[len(journal.records)-1].State != "cleaned" {
				t.Fatal(journal.records)
			}
		})
	}
}

func TestTypedMountPolicyHidesEngineStateAndRejectsWorkspaceRuntimeSockets(t *testing.T) {
	workspace := testutil.SocketDir(t)
	engine := filepath.Join(workspace, ".agent-workflow")
	if err := os.MkdirAll(engine, 0700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(engine, "containers/private")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	lifetime := t.TempDir()
	outside := filepath.Join(t.TempDir(), "api.sock")
	o := LaunchOptions{Policy: Policy{Mode: "container", Image: "fixture", Writable: true}, EngineState: engine, Selection: containerapi.Selection{Transport: containerapi.DockerSDK, Endpoint: "unix://" + outside}, Image: containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"}, Guardian: fixtureGuardian(t, "amd64"), Workspace: workspace, State: state}
	owner := containerapi.Owner{Name: "owned", Labels: map[string]string{"agent-workflow.token": "token"}}
	request, err := BuildRequest(o, owner, lifetime)
	if err != nil {
		t.Fatal(err)
	}
	if len(request.PrivatePaths) != 1 || request.PrivatePaths[0] != "/workspace/.agent-workflow" {
		t.Fatal("engine state and management socket were exposed", request.PrivatePaths)
	}
	for _, mount := range request.Mounts {
		if mount.Source == engine {
			t.Fatal("whole engine state was separately mounted")
		}
	}
	nested := filepath.Join(engine, "nested")
	if err = os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	o.EngineState = nested
	request, err = BuildRequest(o, owner, lifetime)
	if err != nil || len(request.PrivatePaths) != 1 || request.PrivatePaths[0] != "/workspace/.agent-workflow" {
		t.Fatal("nested masks were not collapsed", request.PrivatePaths, err)
	}
	// A selected runtime has a real socket, including when the workspace path
	// enters through macOS's /var symlink.
	socket := filepath.Join(workspace, "runtime.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	o.Selection.Endpoint = "unix://" + socket
	if _, err = BuildRequest(o, owner, lifetime); err == nil {
		t.Fatal("runtime socket inside workspace was exposed")
	}
	o.Selection.Endpoint = "unix://" + outside
	o.EngineState = workspace
	if _, err = BuildRequest(o, owner, lifetime); err == nil {
		t.Fatal("state root was accepted as the workspace")
	}
}
