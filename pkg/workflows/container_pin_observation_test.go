package workflows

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
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/testutil"
	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec"
)

// Actual local Docker wire requests, not a replacement production Runtime or
// callback. Any physical operation is an error; declaration pinning is read-only.
type pinObservationAPI struct {
	mu                     sync.Mutex
	infos, images, effects int
	identity               string
	image                  containerapi.Image
	before                 func(string, int)
	endpoint               string
}

func pinObservationFixture(t *testing.T) (*Executor, *SQLiteStore, *pinObservationAPI) {
	t.Helper()
	e, store, _ := containerExecutor(t)
	f := &pinObservationAPI{identity: "pin-observation", image: containerapi.Image{
		ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64",
		Entrypoint: []string{"sh"}, Cmd: []string{"-c", "true"}, Labels: map[string]string{"fixture": "original"}}}
	listener, err := net.Listen("unix", filepath.Join(testutil.SocketDir(t), "pin.sock"))
	if err != nil {
		t.Fatal(err)
	}
	f.endpoint = "unix://" + listener.Addr().String()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		if path == "/_ping" {
			w.Header().Set("API-Version", "1.56")
			return
		}
		kind := ""
		count := 0
		f.mu.Lock()
		switch {
		case path == "/info":
			f.infos++
			kind = "info"
			count = f.infos
		case strings.HasPrefix(path, "/images/"):
			f.images++
			kind = "image"
			count = f.images
		default:
			f.effects++
		}
		hook := f.before
		f.mu.Unlock()
		if hook != nil {
			hook(kind, count)
		}
		f.mu.Lock()
		identity := f.identity
		image := clonePinImage(f.image)
		f.mu.Unlock()
		switch kind {
		case "info":
			_ = json.NewEncoder(w).Encode(map[string]string{"ID": identity})
		case "image":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": image.ID, "Os": image.OS,
				"Architecture": image.Architecture, "Config": map[string]any{"Entrypoint": image.Entrypoint, "Cmd": image.Cmd, "Labels": image.Labels}})
		default:
			http.Error(w, "physical operation forbidden", http.StatusForbidden)
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	t.Setenv("DOCKER_HOST", f.endpoint)
	t.Setenv("DOCKER_CONTEXT", "")
	return e, store, f
}

func (f *pinObservationAPI) setBefore(hook func(string, int)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before = hook
}

func (f *pinObservationAPI) counts() (int, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.infos, f.images, f.effects
}

func pinObservationSix() map[string]*Workflow {
	w := &Workflow{Jobs: map[string]Job{}}
	for n := 0; n < 6; n++ {
		w.Jobs[fmt.Sprint("job", n)] = Job{Container: &JobContainer{Image: "fixture:exact"}}
	}
	return map[string]*Workflow{"workflows/main.yml": w}
}

func TestContainerPinObservationSixDeclarationsAndSeparateFreshCalls(t *testing.T) {
	e, store, api := pinObservationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	all := pinObservationSix()
	if err := e.pinContainers(ctx, all); err != nil {
		t.Fatal(err)
	}
	if i, m, x := api.counts(); i != 2 || m != 2 || x != 0 {
		t.Fatalf("initial + final only: %d %d effects%d", i, m, x)
	}
	before, _ := json.Marshal(all)
	if err := e.pinContainers(ctx, all); err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(all)
	if string(before) != string(after) {
		t.Fatal("stable retained implementations changed")
	}
	if i, m, x := api.counts(); i != 4 || m != 4 || x != 0 {
		t.Fatalf("retained call must observe freshly: %d %d effects%d", i, m, x)
	}
	if err := e.pinContainers(ctx, pinObservationSix()); err != nil {
		t.Fatal(err)
	}
	if i, m, x := api.counts(); i != 6 || m != 6 || x != 0 {
		t.Fatalf("fresh next call reused old observations: %d %d effects%d", i, m, x)
	}
	for _, table := range []string{"runs", "attempts", "invocations", "action_attempts"} {
		var count int
		if err := store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("declaration pin admitted %s: %d %v", table, count, err)
		}
	}
}

func TestContainerPinObservationPodmanUsesActualFixedProcessAndRetainedEnvironment(t *testing.T) {
	e, store, _ := containerExecutor(t)
	root := t.TempDir()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(root)
	script := `#!` + python + `
import json,os,pathlib,sys
root=pathlib.Path(` + string(encoded) + `);a=sys.argv[1:]
with (root/'calls.jsonl').open('a')as f:f.write(json.dumps({'argv':a,'configuration':os.environ.get('XDG_CONFIG_HOME')})+'\n')
if a[0]=='info':print(json.dumps({'host':{'hostname':'SCRIPTED-pin-only'},'store':{'graphRoot':str(root)}}))
elif a[:2]==['image','inspect']:print(json.dumps([{'Id':'a'*64,'Os':'linux','Architecture':'amd64','Config':{'Cmd':['true']}}]))
else:raise SystemExit(125)
`
	if err = os.WriteFile(filepath.Join(root, "podman"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+":/usr/bin:/bin")
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("CONTAINER_HOST", "")
	t.Setenv("CONTAINER_CONNECTION", "")
	e.CommandExecution = runtimeexec.Policy{Mode: "container", Runtime: "podman", Image: "fixture:exact"}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	all := pinObservationSix()
	commands := [][]string{{"info", "--format", "{{json .}}"}, {"image", "inspect", "fixture:exact"}}
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		// This scripted CLI does not implement the private probe protocol. Its
		// owned, joined refusal must fall back to the original fresh Info read.
		commands = append([][]string{{"unshare", "--", "/proc/self/fd/0", "__podman_identity_probe_v1"}}, commands...)
	}
	var expected [][]string
	for n := 1; n <= 2; n++ {
		for repeat := 0; repeat < 2; repeat++ {
			for _, command := range commands {
				argv := append([]string(nil), command...)
				if n == 2 && argv[0] == "image" {
					argv[2] = "sha256:" + strings.Repeat("a", 64)
				}
				expected = append(expected, argv)
			}
		}
		if err = e.pinContainers(ctx, all); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(root, "calls.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != len(expected) {
			t.Fatalf("scripted real CLI probes: %d, want%d", len(lines), len(expected))
		}
		for index, line := range lines {
			var row struct {
				Argv          []string `json:"argv"`
				Configuration string   `json:"configuration"`
			}
			if err = json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatal(err)
			}
			if row.Configuration != root || !reflect.DeepEqual(row.Argv, expected[index]) {
				t.Fatalf("unexpected process/effect/environment: %s", line)
			}
		}
		for _, job := range all["workflows/main.yml"].Jobs {
			p := job.Container.Implementation
			if p == nil || p.Selection.Transport != "podman-cli-v1" || p.Selection.Executable != filepath.Join(root, "podman") {
				t.Fatalf("retained scripted runtime selection differs: %+v", p)
			}
			var identity struct {
				Host  struct{ Hostname string }
				Store struct{ GraphRoot string }
			}
			if err = json.Unmarshal([]byte(p.Selection.Identity), &identity); err != nil || identity.Host.Hostname != "SCRIPTED-pin-only" || identity.Store.GraphRoot != root {
				t.Fatalf("retained identity did not come from fresh Info: %q %v", p.Selection.Identity, err)
			}
			if !reflect.DeepEqual(p.Image, containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64", Cmd: []string{"true"}}) {
				t.Fatalf("retained scripted image differs: %+v", p.Image)
			}
		}
	}
	var count int
	if err = store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM invocations").Scan(&count); err != nil || count != 0 {
		t.Fatalf("scripted probe admitted runtime invocation: %d %v", count, err)
	}
}

func TestContainerPinObservationFreshEnvironmentCwdAndImageAliasesStayDistinct(t *testing.T) {
	_, _, api := pinObservationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	p := &containerPinObservations{}
	for n := 0; n < 2; n++ {
		if _, _, err := p.resolve(ctx, "docker", "fixture:one"); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, _, err := p.resolve(ctx, "docker", "fixture:one"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if _, _, err := p.resolve(ctx, "docker", "fixture:one"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.resolve(ctx, "docker", "fixture:alias-same-content"); err != nil {
		t.Fatal(err)
	}
	if i, m, x := api.counts(); i != 4 || m != 4 || x != 0 {
		t.Fatalf("different environment/cwd/alias shared facts: %d %d %d", i, m, x)
	}
	if err := p.check(ctx); err != nil {
		t.Fatal(err)
	}
	if i, m, x := api.counts(); i != 8 || m != 8 || x != 0 {
		t.Fatalf("each observation needs final fence: %d %d %d", i, m, x)
	}
	a, _ := freshPinObservationKey("docker", "fixture:one")
	b, _ := freshPinObservationKey("podman", "fixture:one")
	if a == b {
		t.Fatal("fresh runtime not in exact key")
	}
}

func TestContainerPinObservationRetainedSelectionAndEnvironmentStayDistinct(t *testing.T) {
	_, _, api := pinObservationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	p := &containerPinObservations{}
	selection := containerapi.Selection{Transport: containerapi.DockerSDK, Endpoint: api.endpoint, Identity: api.identity}
	a := selection
	a.Environment = []string{"ONE=1", "TWO=2"}
	b := selection
	b.Environment = []string{"TWO=2", "ONE=1"}
	for _, s := range []containerapi.Selection{a, a, b} {
		if _, err := p.retained(ctx, s, api.image.ID); err != nil {
			t.Fatal(err)
		}
	}
	foreign := selection
	foreign.Identity = "foreign-owner"
	if _, err := p.retained(ctx, foreign, api.image.ID); err == nil {
		t.Fatal("foreign identity reused successful facts")
	}
	if i, m, x := api.counts(); i != 3 || m != 2 || x != 0 {
		t.Fatalf("selection/environment keys: %d %d %d", i, m, x)
	}
	if err := p.check(ctx); err != nil {
		t.Fatal(err)
	}
	if i, m, x := api.counts(); i != 5 || m != 4 || x != 0 {
		t.Fatalf("independent final selections: %d %d %d", i, m, x)
	}
	for _, change := range []func(*containerapi.Selection){
		func(s *containerapi.Selection) { s.Transport = containerapi.PodmanCLI },
		func(s *containerapi.Selection) { s.Endpoint += "-foreign" },
		func(s *containerapi.Selection) { s.Executable = "/foreign" },
	} {
		altered := a
		change(&altered)
		if pinObservationKey(a, "same") == pinObservationKey(altered, "same") {
			t.Fatal("selection component omitted")
		}
	}
}

func TestContainerPinObservationFinalIdentityAndFullImageDriftRefuse(t *testing.T) {
	for _, field := range []string{"identity", "id", "os", "architecture", "entrypoint", "cmd", "labels"} {
		t.Run(field, func(t *testing.T) {
			e, _, api := pinObservationFixture(t)
			api.setBefore(func(kind string, count int) {
				if count != 2 {
					return
				}
				api.mu.Lock()
				defer api.mu.Unlock()
				if field == "identity" && kind == "info" {
					api.identity = "replaced"
				}
				if kind != "image" {
					return
				}
				switch field {
				case "id":
					api.image.ID = "sha256:" + strings.Repeat("b", 64)
				case "os":
					api.image.OS = "foreign"
				case "architecture":
					api.image.Architecture = "arm64"
				case "entrypoint":
					api.image.Entrypoint = []string{"foreign"}
				case "cmd":
					api.image.Cmd = []string{"foreign"}
				case "labels":
					api.image.Labels["fixture"] = "foreign"
				}
			})
			if err := e.pinContainers(t.Context(), pinObservationSix()); err == nil {
				t.Fatal("final runtime/image drift accepted")
			}
			if _, _, x := api.counts(); x != 0 {
				t.Fatal("drift admitted physical effects")
			}
		})
	}
}

func TestContainerPinObservationCancellationAndResolutionEnvironmentDriftRefuse(t *testing.T) {
	_, _, api := pinObservationFixture(t)
	p := &containerPinObservations{}
	ctx, cancel := context.WithCancel(t.Context())
	if _, _, err := p.resolve(ctx, "docker", "fixture:one"); err != nil {
		t.Fatal(err)
	}
	cancel()
	beforeI, beforeM, _ := api.counts()
	if _, _, err := p.resolve(ctx, "docker", "fixture:one"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cache use: %v", err)
	}
	if err := p.check(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled final check: %v", err)
	}
	if i, m, _ := api.counts(); i != beforeI || m != beforeM {
		t.Fatal("canceled observation probed again")
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	api.setBefore(func(kind string, count int) {
		if kind == "info" && count == beforeI+1 {
			cancel()
		}
	})
	if _, _, err := (&containerPinObservations{}).resolve(ctx, "docker", "fixture:two"); err == nil {
		t.Fatal("canceled identity resolution accepted")
	}
	api.setBefore(nil)
	t.Setenv("PIN_OBSERVATION_ENV", "before")
	i, _, _ := api.counts()
	api.setBefore(func(kind string, count int) {
		if kind == "info" && count == i+1 {
			_ = os.Setenv("PIN_OBSERVATION_ENV", "during")
		}
	})
	if _, _, err := (&containerPinObservations{}).resolve(t.Context(), "docker", "fixture:three"); err == nil || !strings.Contains(err.Error(), "environment changed") {
		t.Fatalf("unfenced fresh environment: %v", err)
	}
}

func TestContainerPinObservationCancellationDuringFinalFenceAndRetainedReuse(t *testing.T) {
	_, _, api := pinObservationFixture(t)
	p := &containerPinObservations{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	selection := containerapi.Selection{Transport: containerapi.DockerSDK, Endpoint: api.endpoint, Identity: api.identity}
	if _, err := p.retained(ctx, selection, api.image.ID); err != nil {
		t.Fatal(err)
	}
	api.setBefore(func(kind string, count int) {
		if kind == "info" && count == 2 {
			cancel()
		}
	})
	if err := p.check(ctx); err == nil {
		t.Fatal("cancellation during actual final read accepted")
	}
	i, m, _ := api.counts()
	if _, err := p.retained(ctx, selection, api.image.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled retained reuse: %v", err)
	}
	if afterI, afterM, x := api.counts(); afterI != i || afterM != m || x != 0 {
		t.Fatal("canceled retained reuse made a request")
	}
}

func TestContainerPinObservationPerDeclarationGuardianPersistentAndDockerChecksRemain(t *testing.T) {
	for _, injury := range []string{"guardian", "persistent", "docker"} {
		t.Run(injury, func(t *testing.T) {
			e, _, api := pinObservationFixture(t)
			e.packageBinding = &PackageBinding{Name: "fixture"}
			all := pinObservationSix()
			if err := e.pinContainers(t.Context(), all); err != nil {
				t.Fatal(err)
			}
			valid := all["workflows/main.yml"].Jobs["job0"].Container.Implementation
			second := cloneContainerPin(valid)
			w := &Workflow{Jobs: map[string]Job{"ordered": {Container: &JobContainer{Implementation: valid},
				Steps: []Step{{ID: "second", Uses: "docker://fixture:exact", ContainerImplementation: second}}}}}
			switch injury {
			case "guardian":
				second.Guardian.SHA256 = strings.Repeat("f", 64)
			case "persistent":
				second.PersistentState = []PersistentStateBinding{{Package: "foreign", Name: "ledger", Target: "/ledger"}}
			case "docker":
				w.Jobs["ordered"].Steps[0].With = map[string]any{"entrypoint": ""}
			}
			before, _, _ := api.counts()
			if err := e.pinContainers(t.Context(), map[string]*Workflow{"workflows/ordered.yml": w}); err == nil {
				t.Fatal("per-declaration injury accepted after repeated observation")
			}
			if i, _, x := api.counts(); i != before+1 || x != 0 {
				t.Fatalf("first actual observation missing or physical effect: %d %d", i, x)
			}
		})
	}
}

func TestContainerPinObservationValuesDoNotAliasOtherDeclarationsOrRetainedInputs(t *testing.T) {
	e, _, _ := pinObservationFixture(t)
	all := pinObservationSix()
	if err := e.pinContainers(t.Context(), all); err != nil {
		t.Fatal(err)
	}
	w := all["workflows/main.yml"]
	first := w.Jobs["job0"].Container.Implementation
	second := w.Jobs["job1"].Container.Implementation
	before := cloneContainerPin(second)
	first.Image.Labels["fixture"] = "changed"
	first.Image.Cmd[0] = "changed"
	*first.Policy.UID = 4567
	if !reflect.DeepEqual(second, before) {
		t.Fatal("fresh declarations share mutable image or policy")
	}
	shared := cloneContainerPin(second)
	shared.Selection.Environment = []string{"fixture=original"}
	shared.Bundle = &HelperBundle{OriginID: "original", Files: []HelperFile{{Path: "original"}}}
	shared.PersistentState = []PersistentStateBinding{{Name: "original"}}
	a := cloneContainerPin(shared)
	b := cloneContainerPin(shared)
	a.Selection.Environment[0] = "changed"
	a.Bundle.Files[0].Path = "changed"
	a.PersistentState[0].Name = "changed"
	a.Image.Entrypoint[0] = "changed"
	*a.Policy.GID = 5678
	if !reflect.DeepEqual(shared, b) {
		t.Fatal("retained clone aliases input/bundle/persistent/policy")
	}
}
