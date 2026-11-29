package plugins

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func writeDispatcherDescriptor(t *testing.T, root string, d Descriptor) {
	t.Helper()
	encoded, err := yaml.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, DescriptorFile, string(encoded))
}

func dispatcherFixture(t *testing.T) (string, Descriptor) {
	t.Helper()
	root, d, _ := capturedFixture(t)
	d.Skills[0].HostDispatcher = &HostDispatcher{ProtocolVersion: 1, Entrypoint: "host/main.py", Dependencies: []string{"host/lib", "host/data/settings.json", "host/empty"}}
	writeDispatcherDescriptor(t, root, d)
	put(t, root, "host/main.py", "from lib.helper import stage\n# capture must never execute this source\nraise RuntimeError('host code executed')\n")
	put(t, root, "host/lib/helper.py", "def stage():\n    return 'retained'\n")
	put(t, root, "host/data/settings.json", `{"mode":"review"}`)
	put(t, root, "host/undeclared.py", "raise RuntimeError('undeclared module')\n")
	if err := os.Mkdir(filepath.Join(root, "host/empty"), 0755); err != nil {
		t.Fatal(err)
	}
	return root, d
}

func TestDispatcherCaptureRetainsOnlyDeclaredHostClosure(t *testing.T) {
	root, descriptor := dispatcherFixture(t)
	p, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := p.DispatcherManifest("demo")
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Version != 1 || manifest.ProtocolVersion != 1 || manifest.Skill != "demo" || manifest.Entrypoint != "host/main.py" {
		t.Fatalf("incorrect host binding: %+v", manifest)
	}
	var paths []string
	for _, entry := range manifest.Entries {
		paths = append(paths, entry.Path)
		if entry.Path == "host/main.py" && (entry.Kind != "file" || entry.Size == 0 || len(entry.SHA256) != 64) {
			t.Fatalf("missing source identity: %+v", entry)
		}
	}
	want := []string{"host/data/settings.json", "host/empty", "host/lib", "host/lib/helper.py", "host/main.py"}
	if !slices.Equal(paths, want) {
		t.Fatalf("host closure %v; want %v", paths, want)
	}
	if _, err := p.ReadFile("host/undeclared.py"); err == nil {
		t.Fatal("captured undeclared neighboring module")
	}
	digest := manifest.Digest()
	if len(digest) != 64 || !reflect.DeepEqual(p.Descriptor(), descriptor) {
		t.Fatal("invalid host manifest or changed source descriptor")
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	retained, err := p.DispatcherManifest("demo")
	if err != nil || !reflect.DeepEqual(manifest, retained) || retained.Digest() != digest {
		t.Fatalf("source removal changed host closure: %+v, %v", retained, err)
	}
	if _, err := p.ReadFile("host/lib/helper.py"); err != nil {
		t.Fatal("lost host dependency", err)
	}
}

func TestDispatcherEntrypointFromWorkflowHelper(t *testing.T) {
	for _, kind := range []string{"regular source", "directory"} {
		t.Run(kind, func(t *testing.T) {
			root, d := dispatcherFixture(t)
			entrypoint := "workflows/nested/helpers/main.py"
			d.Skills[0].HostDispatcher.Entrypoint = entrypoint
			writeDispatcherDescriptor(t, root, d)
			const source = "raise RuntimeError('host code executed')\n"
			if kind == "directory" {
				if err := os.Mkdir(filepath.Join(root, entrypoint), 0755); err != nil {
					t.Fatal(err)
				}
			} else {
				put(t, root, entrypoint, source)
			}
			// The reusable child workflow declares files: [helpers], so its
			// closure collects the entrypoint before the host binding reads it.
			p, err := Capture(root)
			if kind == "directory" {
				if p != nil || err == nil || !strings.Contains(err.Error(), "skill demo host-dispatcher: "+entrypoint+": requires a regular file") {
					t.Fatalf("accepted a cached directory or rejected for the wrong reason: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			retained, err := p.ReadFile(entrypoint)
			if err != nil || string(retained) != source {
				t.Fatalf("lost cached regular source: %q, %v", retained, err)
			}
			manifest, err := p.DispatcherManifest("demo")
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range manifest.Entries {
				if entry.Path == entrypoint && entry.Kind == "file" && entry.Size == int64(len(source)) {
					return
				}
			}
			t.Fatalf("missing cached regular entrypoint in host manifest: %+v", manifest)
		})
	}
}

func TestDispatcherAccessorsDoNotMutateCapturedBinding(t *testing.T) {
	root, _ := dispatcherFixture(t)
	p, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	original, _ := p.DispatcherManifest("demo")
	digest := p.Digest()
	d := p.Descriptor()
	d.Skills[0].HostDispatcher.Entrypoint = "changed.py"
	d.Skills[0].HostDispatcher.Dependencies[0] = "changed"
	binding, err := p.Binding("demo")
	if err != nil {
		t.Fatal(err)
	}
	binding.HostDispatcher.ProtocolVersion = 99
	binding.HostDispatcher.Dependencies[0] = "other"
	mutated, _ := p.DispatcherManifest("demo")
	mutated.Entries[0].SHA256 = "changed"
	again, err := p.DispatcherManifest("demo")
	if err != nil || !reflect.DeepEqual(original, again) || p.Digest() != digest {
		t.Fatalf("accessor mutation changed captured host identity: %+v, %v", again, err)
	}
	if _, err := p.DispatcherManifest("unknown"); err == nil {
		t.Fatal("accepted unknown dispatcher skill")
	}
}

func TestDispatcherIdentityTracksClosureWithoutInstallationLocation(t *testing.T) {
	for _, change := range []string{"entrypoint", "dependency", "mode", "directory member", "unrelated resource", "undeclared neighbor", "relocation"} {
		t.Run(change, func(t *testing.T) {
			if change == "mode" && runtime.GOOS == "windows" {
				t.Skip("distinct POSIX permission bits required")
			}
			root, _ := dispatcherFixture(t)
			before, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			hostBefore, _ := before.DispatcherManifest("demo")
			switch change {
			case "entrypoint":
				put(t, root, "host/main.py", "# changed entrypoint\n")
			case "dependency":
				put(t, root, "host/data/settings.json", "{}")
			case "mode":
				if err := os.Chmod(filepath.Join(root, "host/main.py"), 0700); err != nil {
					t.Fatal(err)
				}
			case "directory member":
				put(t, root, "host/lib/added.py", "# explicitly covered directory member\n")
			case "unrelated resource":
				put(t, root, "assets/raw.bin", "changed workflow resource")
			case "undeclared neighbor":
				put(t, root, "host/undeclared.py", "# still undeclared\n")
			case "relocation":
				relocated := filepath.Join(t.TempDir(), "relocated host package with spaces")
				if err := os.Rename(root, relocated); err != nil {
					t.Fatal(err)
				}
				root = relocated
			}
			after, err := Capture(root)
			if err != nil {
				t.Fatal(err)
			}
			hostAfter, _ := after.DispatcherManifest("demo")
			hostChanged := change == "entrypoint" || change == "dependency" || change == "mode" || change == "directory member"
			if (hostBefore.Digest() != hostAfter.Digest()) != hostChanged {
				t.Fatal("host identity did not follow only declared closure changes")
			}
			packageChanged := hostChanged || change == "unrelated resource"
			if (before.Digest() != after.Digest()) != packageChanged {
				t.Fatal("package identity did not follow declared package changes")
			}
		})
	}
}

func TestDispatcherRejectsInvalidDeclarationsAndClosure(t *testing.T) {
	for _, scenario := range []string{"version", "absolute", "traversal", "noncanonical", "expression", "command", "duplicate", "descriptor", "missing entrypoint", "entrypoint directory", "missing dependency", "compiled dependency", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			root, d := dispatcherFixture(t)
			dispatcher := d.Skills[0].HostDispatcher
			switch scenario {
			case "version":
				dispatcher.ProtocolVersion = 2
			case "absolute":
				dispatcher.Entrypoint = "/host/main.py"
			case "traversal":
				dispatcher.Dependencies = []string{"host/../host/lib"}
			case "noncanonical":
				dispatcher.Entrypoint = "./host/main.py"
			case "expression":
				dispatcher.Entrypoint = "${{ inputs.path }}.py"
			case "command":
				dispatcher.Entrypoint = "host/main.sh"
			case "duplicate":
				dispatcher.Dependencies = []string{"host/main.py"}
			case "descriptor":
				dispatcher.Dependencies = []string{DescriptorFile}
			case "missing entrypoint":
				dispatcher.Entrypoint = "host/missing.py"
			case "entrypoint directory":
				dispatcher.Entrypoint = "host/directory.py"
				if err := os.Mkdir(filepath.Join(root, dispatcher.Entrypoint), 0755); err != nil {
					t.Fatal(err)
				}
			case "missing dependency":
				dispatcher.Dependencies = []string{"host/missing"}
			case "compiled dependency":
				put(t, root, "host/lib/extension.so", "not Python source")
			case "symlink":
				if runtime.GOOS == "windows" {
					t.Skip("requires symlink permission")
				}
				if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), filepath.Join(root, "host/lib/escape.py")); err != nil {
					t.Fatal(err)
				}
			}
			writeDispatcherDescriptor(t, root, d)
			if _, err := Capture(root); err == nil {
				t.Fatal("accepted invalid dispatcher", scenario)
			}
		})
	}
}

func TestDispatcherRejectsUnknownProtocolFields(t *testing.T) {
	root, d := dispatcherFixture(t)
	encoded, err := yaml.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "protocol-version: 1") {
			indent := line[:len(line)-len(strings.TrimLeft(line, " "))]
			text = strings.Replace(text, line, line+"\n"+indent+"command: arbitrary", 1)
			break
		}
	}
	if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "command") {
		t.Fatalf("accepted command escape or failed for wrong reason: %v", err)
	}
	// Existing descriptors retain their absent opt-in in both public encodings.
	d.Skills[0].HostDispatcher = nil
	writeDispatcherDescriptor(t, root, d)
	p, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := p.DispatcherManifest("demo")
	encoded, jsonErr := json.Marshal(p.Descriptor())
	if err != nil || manifest != nil || jsonErr != nil || strings.Contains(string(encoded), "host-dispatcher") {
		t.Fatalf("ordinary binding changed: %s, %+v, %v, %v", encoded, manifest, err, jsonErr)
	}
}

func TestDispatcherBuildRejectsUnavailableRouteBeforeOutput(t *testing.T) {
	for _, targets := range [][]string{{"codex"}, {"claude"}, {"codex", "claude"}} {
		root, _ := dispatcherFixture(t)
		captured, err := Capture(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateBuild(captured, targets); err == nil || !strings.Contains(err.Error(), "runtime integration is unavailable") {
			t.Fatalf("advertised an unavailable dispatcher route: %v", err)
		}
		if source, err := captured.Admission("demo"); err == nil || source != nil || !strings.Contains(err.Error(), "bypass the dispatcher") {
			t.Fatalf("allowed direct admission to bypass the unavailable dispatcher: %+v, %v", source, err)
		}
		if report := Check(root); report.Passed || len(report.Diagnostics) != 1 || !strings.Contains(report.Diagnostics[0].Reason, "runtime integration is unavailable") {
			t.Fatalf("check accepted an unavailable route: %+v", report)
		}
		output := filepath.Join(t.TempDir(), "must not exist")
		if _, err := Build(root, output, targets); err == nil || !strings.Contains(err.Error(), "runtime integration is unavailable") {
			t.Fatalf("built dispatcher without its runtime: %v", err)
		}
		if _, err := os.Stat(output); !os.IsNotExist(err) {
			t.Fatalf("rejected build changed output: %v", err)
		}
	}
}

func TestDispatcherOrdinaryBuildPreservesDirectRoute(t *testing.T) {
	root, _, _ := capturedFixture(t)
	output := filepath.Join(t.TempDir(), "ordinary build")
	if _, err := Build(root, output, []string{"codex", "claude"}); err != nil {
		t.Fatal(err)
	}
	entry, err := os.ReadFile(filepath.Join(output, "demo/plugins/demo/skills/demo/SKILL.md"))
	if err != nil || !strings.Contains(string(entry), invocationGuidance("demo")) || strings.Contains(string(entry), "plugin dispatch") {
		t.Fatalf("ordinary generated route changed: %s, %v", entry, err)
	}
	p, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Admission("demo"); err != nil {
		t.Fatal("ordinary admission changed", err)
	}
}

func TestDispatcherManifestVersionOneEncoding(t *testing.T) {
	manifest := HostDispatcherManifest{Version: 1, ProtocolVersion: 1, Skill: "demo", Entrypoint: "host/main.py", ModuleRoot: "host", Entries: []PackageEntry{{Path: "host/main.py", Kind: "file", Mode: 0644, Size: 0, SHA256: strings.Repeat("0", 64)}}}
	encoded, err := json.Marshal(manifest)
	const want = `{"version":1,"protocol_version":1,"skill":"demo","entrypoint":"host/main.py","module_root":"host","entries":[{"path":"host/main.py","kind":"file","mode":420,"size":0,"sha256":"0000000000000000000000000000000000000000000000000000000000000000"}]}`
	if err != nil || string(encoded) != want {
		t.Fatalf("version-1 host identity encoding changed: %s, %v", encoded, err)
	}
}

func TestDispatcherRejectsCompiledFilesInsideDeclaredDirectory(t *testing.T) {
	for _, extension := range []string{".pyc", ".PYO", ".so", ".pyd", ".dll", ".dylib"} {
		t.Run(extension, func(t *testing.T) {
			root, _ := dispatcherFixture(t)
			put(t, root, "host/lib/extension"+extension, "compiled artifact")
			if _, err := Capture(root); err == nil || !strings.Contains(err.Error(), "compiled dependency") {
				t.Fatalf("accepted a compiled host dependency: %v", err)
			}
		})
	}
}
