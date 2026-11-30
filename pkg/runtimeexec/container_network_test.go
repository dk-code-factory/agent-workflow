package runtimeexec

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"github.com/dk-code-factory/agent-workflow/pkg/runtimeexec/network"
)

func TestContainerWorkloadArgumentsPreserveManagedImage(t *testing.T) {
	for _, tc := range []struct{ name, workspace string }{{"prefix", filepath.Dir(process.ManagedContainerImage)}, {"equal", process.ManagedContainerImage}, {"root", "/"}} {
		t.Run(tc.name, func(t *testing.T) {
			argv := []string{"__managed_image_v1", strings.Repeat("a", 64), "1", process.ManagedContainerImage, filepath.Join(tc.workspace, "task")}
			mapped, err := containerWorkloadArguments(argv, tc.workspace, false)
			if err != nil || mapped[3] != process.ManagedContainerImage || mapped[4] != "/workspace/task" || argv[4] != filepath.Join(tc.workspace, "task") {
				t.Fatalf("image or host argument mapping changed: %q %v", mapped, err)
			}
		})
	}
	for _, argv := range [][]string{{"__managed_image_v1"}, {"__managed_image_v1", "hash", "1", "/workspace/managed-codex", "arg"}} {
		if _, err := containerWorkloadArguments(argv, "/", false); err == nil {
			t.Fatal("malformed managed marker accepted")
		}
	}
}

func TestBuildContainerPreservesManagedImageAndHostArguments(t *testing.T) {
	t.Setenv("HOME", "") // Pure command construction; no root filesystem is mounted.
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, workspace string }{{"root", "/"}, {"ordinary", workspace}} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("__managed_image_v1", strings.Repeat("a", 64), "1", process.ManagedContainerImage, filepath.Join(tc.workspace, "task"))
			args, err := BuildContainer(cmd, Policy{Mode: "container", Image: "fixture"}, ContainerOptions{Workspace: tc.workspace, State: t.TempDir()}, containerapi.Owner{}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			child := args[len(args)-len(cmd.Args):]
			if child[0] != "__managed_image_v1" || child[3] != process.ManagedContainerImage || child[4] != "/workspace/task" {
				t.Fatalf("managed command composition changed: %q", child)
			}
		})
	}
}

func TestBuildContainerMapsOrdinaryAndBridgeArguments(t *testing.T) {
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, bridge := range []bool{false, true} {
		t.Run(fmt.Sprintf("bridge=%v", bridge), func(t *testing.T) {
			cmd := exec.Command(filepath.Join(workspace, "tool"), filepath.Join(workspace, "script"), workspace, filepath.Join(workspace, "task"))
			args, err := BuildContainer(cmd, Policy{Mode: "container", Image: "fixture"}, ContainerOptions{Workspace: workspace, State: t.TempDir(), Bridge: bridge}, containerapi.Owner{}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			child := args[len(args)-len(cmd.Args):]
			script := "/workspace/script"
			if bridge {
				script = ContainerBridge
			}
			if child[0] != "/workspace/tool" || child[1] != script || child[2] != "/workspace" || child[3] != "/workspace/task" {
				t.Fatalf("ordinary/bridge mapping changed: %q", child)
			}
		})
	}
}

func TestContainerNetworkPolicyRejectsUnsupportedAndConflictingModes(t *testing.T) {
	for _, mode := range []string{"", "none", "bridge"} {
		p := Policy{Mode: "container", Image: "fixture", NetworkMode: mode}
		if err := p.ValidateFor("linux"); err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var retained Policy
		if err = json.Unmarshal(data, &retained); err != nil || retained.NetworkMode != mode {
			t.Fatalf("network selection was not retained: %+v %v", retained, err)
		}
	}
	for _, p := range []Policy{
		{Mode: "container", Image: "fixture", NetworkMode: "host"},
		{Mode: "container", Image: "fixture", NetworkMode: "container:other"},
		{Mode: "container", Image: "fixture", NetworkMode: "custom-network"},
		{Mode: "local", NetworkMode: "bridge"},
		{NetworkMode: "none"},
		{Mode: "container", Image: "fixture", NetworkMode: "bridge", NetworkRuntime: "team"},
		{Mode: "container", Image: "fixture", NetworkMode: "none", NetworkRuntime: "team"},
		{Mode: "container", Image: "fixture", NetworkMode: "bridge", Network: &network.Reference{}},
	} {
		if err := p.ValidateFor("linux"); err == nil {
			t.Fatalf("accepted unsupported/conflicting policy: %+v", p)
		}
	}
}

func TestContainerBuildersHonorExplicitNetworkSelection(t *testing.T) {
	for _, mode := range []string{"", "none", "bridge"} {
		t.Run("mode="+mode, func(t *testing.T) {
			policy := Policy{Mode: "container", Image: "fixture", NetworkMode: mode}
			options := LaunchOptions{
				Policy:   policy,
				Image:    containerapi.Image{ID: "sha256:" + strings.Repeat("a", 64), OS: "linux", Architecture: "amd64"},
				Guardian: fixtureGuardian(t, "amd64"), Workspace: t.TempDir(), State: t.TempDir(),
			}
			owner := containerapi.Owner{Name: "owned", Labels: map[string]string{"agent-workflow.token": "token"}}
			request, err := BuildRequest(options, owner, t.TempDir())
			if err != nil || request.Network != mode {
				t.Fatalf("typed request network=%q; want %q: %v", request.Network, mode, err)
			}
			args, err := BuildContainer(exec.Command("echo", "hello"), policy, ContainerOptions{Workspace: options.Workspace, State: options.State}, owner, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for i, arg := range args {
				if arg == "--network" {
					found = true
					if i+1 >= len(args) || args[i+1] != mode {
						t.Fatalf("incorrect legacy network flag: %q", args)
					}
				}
			}
			if found != (mode != "") {
				t.Fatalf("legacy default/selection changed: %q", args)
			}
		})
	}
}

func TestManagedImagePlatformAndLabelsAreCheckedBeforeCreation(t *testing.T) {
	for _, scenario := range []string{"valid", "foreign-platform", "unknown-platform", "wrong-label"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			python, err := exec.LookPath("python3")
			if err != nil {
				t.Fatal(err)
			}
			encoded, _ := json.Marshal(root)
			runtimePath := filepath.Join(root, "podman")
			script := `#!` + python + `
import json, pathlib, sys
root = pathlib.Path(` + string(encoded) + `)
args = sys.argv[1:]
with (root / "calls.jsonl").open("a") as stream:
    stream.write(json.dumps(args) + "\n")
record = root / "object.json"
if args[0] == "info":
    print(json.dumps({"host":{"hostname":"fixture"},"store":{"graphRoot":str(root)}}))
elif args[:2] == ["system", "connection"]:
    print("[]")
elif args[:2] == ["image", "inspect"]:
    print((root / "image.json").read_text())
elif args[0] == "create":
    labels = dict(args[i+1].split("=",1) for i,a in enumerate(args) if a == "--label")
    record.write_text(json.dumps({"Id":"b"*64,"Name":args[args.index("--name")+1],"Config":{"Labels":labels}}))
    print("b"*64)
elif args[:2] == ["container", "inspect"]:
    if record.exists(): print("["+record.read_text()+"]")
    else: sys.exit(125)
elif args[0] == "ps":
    if record.exists():
        obj=json.loads(record.read_text());print(obj["Id"]+" "+obj["Name"])
elif args[0] == "rm":
    record.unlink()
else:
    sys.exit(99)
`
			if err := os.WriteFile(runtimePath, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			platform := "amd64"
			label := strings.Repeat("a", 64)
			if scenario == "foreign-platform" {
				platform = "arm64"
			}
			if scenario == "unknown-platform" {
				platform = ""
			}
			if scenario == "wrong-label" {
				label = strings.Repeat("b", 64)
			}
			raw := fmt.Sprintf(`[{"Os":"linux","Architecture":%q,"Config":{"Labels":{"agent-workflow.guardian-protocol":"1","agent-workflow.managed-binary":%q}}}]`, platform, label)
			if err := os.WriteFile(filepath.Join(root, "image.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			journal := &networkPreparationJournal{}
			ctx := WithBinding(t.Context(), Binding{Journal: journal, Dir: t.TempDir(), RunID: "run", LogicalID: "step", Owner: "owner", Generation: 1})
			policy := Policy{Mode: "container", Runtime: "podman", Image: "sha256:" + strings.Repeat("c", 64), NetworkMode: "none"}
			var owned containerapi.Owner
			options := ContainerOptions{Workspace: t.TempDir(), State: t.TempDir(), Root: root, RequiredPlatform: "linux/amd64", RequiredLabels: map[string]string{"agent-workflow.managed-binary": strings.Repeat("a", 64)}, Owned: func(owner containerapi.Owner) { owned = owner }}
			cmd := exec.CommandContext(ctx, "unused-workload")
			stop, prepareErr := PrepareContainer(ctx, cmd, policy, options)
			if stop != nil {
				t.Cleanup(stop)
			}
			if scenario == "valid" {
				if prepareErr != nil || stop == nil || owned.ID != strings.Repeat("b", 64) || journal.record.State != "launching" {
					t.Fatalf("verified image did not reach owned creation: owner=%+v state=%s err=%v", owned, journal.record.State, prepareErr)
				}
				stop()
				if journal.record.State != "cleaned" {
					t.Fatalf("owned fake container not cleaned: %+v", journal.record)
				}
				if _, err := os.Stat(filepath.Join(root, "object.json")); !os.IsNotExist(err) {
					t.Fatalf("fake container remains: %v", err)
				}
			} else if prepareErr == nil {
				t.Fatal("unverified image admitted to preparation")
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			creates := 0
			for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
				var args []string
				if err := json.Unmarshal([]byte(line), &args); err != nil {
					t.Fatal(err)
				}
				if len(args) > 0 && args[0] == "create" {
					creates++
				}
			}
			want := 0
			if scenario == "valid" {
				want = 1
			}
			if creates != want {
				t.Fatalf("container creates=%d; want %d: %s", creates, want, calls)
			}
		})
	}
}
