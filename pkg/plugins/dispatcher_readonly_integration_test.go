//go:build linux

package plugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dk-code-factory/agent-workflow/internal/buildinfo"
	"github.com/dk-code-factory/agent-workflow/pkg/process"
	"golang.org/x/sys/unix"
)

type dispatcherReadOnlyFixture struct {
	Root, Workspace, Cache, Python, Target string
	PackageDev, PackageInode               uint64
	HostNamespaceDev, HostNamespaceInode   uint64
}

// Like the maintained filesystem fault fixture, this check enters a private
// user/mount namespace. No container, provider or publication service is used.
func TestGeneratedDispatcherRoutesOnReadOnlyBind(t *testing.T) {
	if encoded := os.Getenv("AW_DISPATCH_READONLY_FIXTURE"); encoded != "" {
		var fixture dispatcherReadOnlyFixture
		if os.Getenv("AGENT_WORKFLOW_TEST_READONLY_DISPATCH") != "1" || json.Unmarshal([]byte(encoded), &fixture) != nil {
			t.Fatal("invalid private read-only fixture invocation")
		}
		dispatcherReadOnlyNamespace(t, fixture)
		return
	}
	switch os.Getenv("AGENT_WORKFLOW_TEST_READONLY_DISPATCH") {
	case "":
		t.Skip("explicit private mount-namespace fixture not selected")
	case "1":
	default:
		t.Fatal("AGENT_WORKFLOW_TEST_READONLY_DISPATCH must be 1 when selected")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	python, err = filepath.EvalSymlinks(python)
	if err != nil || !filepath.IsAbs(python) {
		t.Fatal("absolute existing Python interpreter required", err)
	}
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Fatal("private namespace prerequisite unavailable", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"codex", "claude"} {
		if !t.Run(target, func(t *testing.T) {
			dispatcherReadOnlyParent(t, target, python, unshare, self)
		}) {
			return
		}
	}
}

func dispatcherReadOnlyParent(t *testing.T, target, python, unshare, self string) {
	t.Helper()
	owned, err := os.MkdirTemp("", "dispatcher-readonly-")
	if err != nil {
		t.Fatal(err)
	}
	remove := true
	t.Cleanup(func() {
		if !remove {
			t.Logf("read-only fixture retained after failure at %s", owned)
			return
		}
		if err := os.RemoveAll(owned); err != nil {
			t.Error(err)
		}
	})
	root := filepath.Join(owned, "relocated installed package with spaces")
	if err := os.Rename(builtDispatcher(t, dispatcherReadOnlyProcedure, []string{target}), root); err != nil {
		t.Fatal(err)
	}
	fixture := dispatcherReadOnlyFixture{Root: root, Workspace: filepath.Join(owned, "hostile workspace"), Cache: filepath.Join(owned, "writable cache"), Python: python, Target: target}
	for _, directory := range []string{fixture.Workspace, fixture.Cache, filepath.Join(fixture.Workspace, "control/nested"), filepath.Join(owned, "tmp")} {
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
	}
	put(t, fixture.Workspace, "control/settings.json", `{"mode":"review"}`)
	for _, name := range []string{"json.py", "pathlib.py", "sitecustomize.py", "engine_bootstrap.py"} {
		put(t, fixture.Workspace, name, "raise RuntimeError('hostile import')\n")
	}
	var packageStat, namespaceStat unix.Stat_t
	if err := unix.Stat(root, &packageStat); err != nil {
		t.Fatal(err)
	}
	namespace, err := os.Open("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	defer namespace.Close()
	if err := unix.Fstat(int(namespace.Fd()), &namespaceStat); err != nil {
		t.Fatal(err)
	}
	fixture.PackageDev, fixture.PackageInode = uint64(packageStat.Dev), packageStat.Ino
	fixture.HostNamespaceDev, fixture.HostNamespaceInode = uint64(namespaceStat.Dev), namespaceStat.Ino
	before := dispatcherPhysicalPackage(t, root)
	captured, err := Capture(root)
	if err != nil {
		t.Fatal(err)
	}
	hostMounts := dispatcherFixtureMounts(t, root, false)
	if len(hostMounts) != 0 {
		t.Fatal("disposable package unexpectedly contains a host mount", hostMounts)
	}
	encoded, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--user", "--map-root-user", "--mount", "--propagation", "private", "--"}
	if os.Geteuid() == 0 {
		args = []string{"--mount", "--propagation", "private", "--"}
	}
	args = append(args, self, "-test.run=^TestGeneratedDispatcherRoutesOnReadOnlyBind$", "-test.timeout=35s", "-test.v")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, unshare, args...)
	cmd.Dir = fixture.Workspace
	cmd.Env = []string{"PATH=" + filepath.Dir(python) + ":/usr/bin:/bin", "HOME=" + fixture.Workspace, "LANG=C.UTF-8", "TMPDIR=" + filepath.Join(owned, "tmp"), "GORACE=atexit_sleep_ms=0", "PYTHONDONTWRITEBYTECODE=1", "PYTHONPATH=" + fixture.Workspace, "PYTHONHOME=" + fixture.Workspace, "XDG_CACHE_HOME=" + fixture.Cache, "AGENT_WORKFLOW_TEST_READONLY_DISPATCH=1", "AW_DISPATCH_READONLY_FIXTURE=" + string(encoded)}
	cmd.ExtraFiles = []*os.File{namespace}
	cleanup, err := process.SuperviseWithOptions(cmd, process.SupervisionOptions{InheritDescriptors: []int{3}})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	remove = false
	runErr := cmd.Run() // Wait joins the existing descendant guardian and helper.
	cleanup()
	var currentNamespace unix.Stat_t
	if err := unix.Stat("/proc/self/ns/mnt", &currentNamespace); err != nil || uint64(currentNamespace.Dev) != fixture.HostNamespaceDev || currentNamespace.Ino != fixture.HostNamespaceInode || !reflect.DeepEqual(hostMounts, dispatcherFixtureMounts(t, root, false)) {
		t.Fatal("host namespace or fixture mount table changed", err)
	}
	after := dispatcherPhysicalPackage(t, root)
	retained, captureErr := Capture(root)
	if !reflect.DeepEqual(before, after) || captureErr != nil || captured.Digest() != retained.Digest() || !reflect.DeepEqual(captured.Manifest(), retained.Manifest()) {
		t.Fatal("joined namespace helper changed installed package entries, bytes, modes or manifest", captureErr, output.String())
	}
	t.Logf("package before=%s after=%s manifest=%s digest=%s", dispatcherReadOnlyJSON(t, before), dispatcherReadOnlyJSON(t, after), dispatcherReadOnlyJSON(t, captured.Manifest()), captured.Digest())
	if runErr != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 0 {
		t.Fatalf("private namespace unavailable or fixture failed; no qualification: %v\n%s", runErr, &output)
	}
	remove = true
	t.Logf("joined private namespace fixture for %s; host mount unchanged:\n%s", target, &output)
}

const dispatcherReadOnlyProcedure = `import errno, os, stat, sys
from pathlib import Path
from lib.helper import stage

def dispatch(context, engine):
    package = Path(context['scope']['original_root'])
    workspace = Path(context['scope']['workspace'])
    asset, nested = package/'host/data/settings.json', package/'host/empty'
    control, writable = workspace/'control/settings.json', workspace/'control/nested'
    for path, mode in ((asset, 0o644), (nested, 0o755), (control, 0o644), (writable, 0o755)):
        value = path.stat()
        assert value.st_uid == os.geteuid() and stat.S_IMODE(value.st_mode) == mode
    original = asset.read_bytes()
    assert original == control.read_bytes()
    control.write_text('workspace writable')
    (writable/'created').write_text('nested writable')
    cache = Path(os.environ['XDG_CACHE_HOME'])/'write-control'
    cache.write_text('cache writable')
    assert cache.stat().st_uid == os.geteuid() and stat.S_IMODE(cache.stat().st_mode) == 0o644
    try:
        with asset.open('wb') as stream:
            stream.write(b'unexpected mutation')
    except OSError as error:
        assert error.errno == errno.EROFS, error
    else:
        raise AssertionError('existing package asset was writable')
    try:
        (nested/'unexpected').write_text('unexpected mutation')
    except OSError as error:
        assert error.errno == errno.EROFS, error
    else:
        raise AssertionError('nested package directory was writable')
    assert asset.read_bytes() == original and not (nested/'unexpected').exists()
    return {'stage':stage(), 'data':engine.read_asset('host/data/settings.json').decode(),
            'python':sys.executable, 'overwrite':'EROFS', 'create':'EROFS',
            'isolated':bool(sys.flags.isolated and sys.flags.no_site and sys.dont_write_bytecode)}
`

func dispatcherReadOnlyNamespace(t *testing.T, fixture dispatcherReadOnlyFixture) {
	t.Helper()
	// FD3 is the real parent mount namespace, forwarded by the maintained
	// guardian. Compare actual namespace objects before any mount syscall.
	hostNamespace := os.NewFile(3, "parent-mount-namespace")
	if hostNamespace == nil {
		t.Fatal("missing inherited parent namespace")
	}
	var parent, current, packageStat unix.Stat_t
	var namespaceFS unix.Statfs_t
	if unix.Fstat(3, &parent) != nil || unix.Fstatfs(3, &namespaceFS) != nil || namespaceFS.Type != unix.NSFS_MAGIC || uint64(parent.Dev) != fixture.HostNamespaceDev || parent.Ino != fixture.HostNamespaceInode {
		hostNamespace.Close()
		t.Fatal("inherited parent namespace identity is unconfirmed")
	}
	hostNamespace.Close() // Never pass the host namespace handle to Python.
	if err := unix.Stat("/proc/self/ns/mnt", &current); err != nil || (current.Dev == parent.Dev && current.Ino == parent.Ino) {
		t.Fatal("refusing mount in parent namespace", err)
	}
	if !filepath.IsAbs(fixture.Root) || !strings.Contains(fixture.Root, " ") || fixture.Root == "/" {
		t.Fatal("relocated disposable package path with spaces required")
	}
	if err := unix.Lstat(fixture.Root, &packageStat); err != nil || uint64(packageStat.Dev) != fixture.PackageDev || packageStat.Ino != fixture.PackageInode || packageStat.Mode&unix.S_IFMT != unix.S_IFDIR || packageStat.Uid != uint32(os.Geteuid()) {
		t.Fatal("owned disposable package identity changed", err)
	}
	if len(dispatcherFixtureMounts(t, fixture.Root, true)) != 0 {
		t.Fatal("fixture already contains a mount")
	}
	var backing unix.Statfs_t
	if err := unix.Statfs(fixture.Root, &backing); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(fixture.Root, fixture.Root, "", unix.MS_BIND, ""); err != nil {
		t.Fatal("private fixture bind unavailable", err)
	}
	defer func() {
		if err := unix.Unmount(fixture.Root, 0); err != nil {
			t.Error("private fixture unmount failed", err)
		}
	}()
	// Preserve inherited mount restrictions when remounting inside a user namespace.
	flags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY)
	flags |= uintptr(backing.Flags) & (unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME)
	if err := unix.Mount("", fixture.Root, "", flags, ""); err != nil {
		t.Fatal("private read-only remount unavailable", err)
	}
	var mounted unix.Statfs_t
	mounts := dispatcherFixtureMounts(t, fixture.Root, true)
	if err := unix.Statfs(fixture.Root, &mounted); err != nil || mounted.Flags&unix.ST_RDONLY == 0 || len(mounts) != 1 || !strings.Contains(","+strings.Fields(mounts[0])[5]+",", ",ro,") {
		t.Fatal("private read-only bind not independently observed", err, mounts)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	result, err := Dispatch(ctx, fixture.Python, fixture.Root, fixture.Workspace, "original", "demo", json.RawMessage(`{}`), io.Discard, DispatcherOperations{})
	cancel()
	var declared struct {
		Stage, Data, Python, Overwrite, Create string
		Isolated                               bool
	}
	if err != nil || json.Unmarshal(result, &declared) != nil || declared.Stage != "retained" || declared.Data != `{"mode":"review"}` || declared.Overwrite != "EROFS" || declared.Create != "EROFS" || !declared.Isolated {
		t.Fatal("actual declared procedure failed under private read-only bind", string(result), err)
	}
	dispatcherReadOnlyInterpreter(t, fixture.Python, declared.Python)
	for name, want := range map[string]string{"control/settings.json": "workspace writable", "control/nested/created": "nested writable"} {
		if data, err := os.ReadFile(filepath.Join(fixture.Workspace, name)); err != nil || string(data) != want {
			t.Fatal("writable workspace control failed", name, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(fixture.Cache, "write-control")); err != nil || string(data) != "cache writable" {
		t.Fatal("separate writable cache control failed", err)
	}
	tools := t.TempDir()
	put(t, tools, "python3", "#!/bin/sh\nexit 99\n")
	put(t, tools, "gh", "#!"+fixture.Python+" -ISB\nimport sys\nif sys.argv[1:] == ['attestation','verify','--help']: print('--source-ref --source-digest --signer-digest --signer-workflow --bundle')\nelse: sys.exit('unexpected network operation')\n")
	for _, tool := range []string{"gh", "python3"} {
		if err := os.Chmod(filepath.Join(tools, tool), 0755); err != nil {
			t.Fatal(err)
		}
	}
	archive, digest := fakeBuildEngine(t, fixture.Python, buildinfo.Version)
	engineArgs := []string{"plugin", "dispatch", "--plugin-root", fixture.Root, "--workspace", fixture.Workspace, "--request-id", "original", "--request-file", "REQUEST.json", "demo"}
	args := append([]string{"-I", "-S", "-B", filepath.Join(fixture.Root, "scripts/agent-workflow"), "exec", "--candidate-archive", archive, "--sha256", digest, "--"}, engineArgs...)
	ctx, cancel = context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fixture.Python, args...)
	cmd.Dir, cmd.Env = fixture.Workspace, append(os.Environ(), "PATH="+tools, "AGENT_WORKFLOW_DISPATCH_PYTHON=/foreign/interpreter")
	cleanup, err := process.Supervise(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var output, diagnostic bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &diagnostic
	err = cmd.Run()
	cleanup()
	var launcher struct {
		Args   []string `json:"argv"`
		Python string   `json:"python"`
	}
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 7 || json.Unmarshal(output.Bytes(), &launcher) != nil || !reflect.DeepEqual(launcher.Args, engineArgs) {
		t.Fatal("generated launcher fake-engine boundary failed", err, output.String(), diagnostic.String())
	}
	dispatcherReadOnlyInterpreter(t, fixture.Python, launcher.Python)
	t.Logf("private namespace inode=%d differs from host=%d; actual declared procedure=%s; separate fake-engine launcher argv=%s", current.Ino, parent.Ino, result, dispatcherReadOnlyJSON(t, launcher.Args))
}

func dispatcherReadOnlyInterpreter(t *testing.T, expected, actual string) {
	t.Helper()
	want, err := os.Stat(expected)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.Stat(actual)
	if err != nil || !os.SameFile(want, got) {
		t.Fatal("exact isolated interpreter changed", actual, err)
	}
}

func dispatcherFixtureMounts(t *testing.T, root string, requirePrivate bool) []string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	var mounts []string
	decode := strings.NewReplacer("\\040", " ", "\\011", "\t", "\\012", "\n", "\\134", "\\")
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		parts := strings.SplitN(line, " - ", 2)
		fields := strings.Fields(parts[0])
		if len(parts) != 2 || len(fields) < 6 {
			t.Fatal("invalid kernel mountinfo")
		}
		if requirePrivate {
			for _, field := range fields[6:] {
				if strings.HasPrefix(field, "shared:") || strings.HasPrefix(field, "master:") || strings.HasPrefix(field, "propagate_from:") {
					t.Fatal("mount propagation is not private", field)
				}
			}
		}
		target := decode.Replace(fields[4])
		if target == root || strings.HasPrefix(target, root+"/") {
			mounts = append(mounts, line)
		}
	}
	return mounts
}

type dispatcherPhysicalEntry struct {
	Path   string      `json:"path"`
	Mode   fs.FileMode `json:"mode"`
	Size   int64       `json:"size"`
	SHA256 string      `json:"sha256,omitempty"`
}

func dispatcherPhysicalPackage(t *testing.T, root string) []dispatcherPhysicalEntry {
	t.Helper()
	var entries []dispatcherPhysicalEntry
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected installed package entry %s", name)
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		record := dispatcherPhysicalEntry{Path: filepath.ToSlash(relative), Mode: info.Mode()}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			record.Size, record.SHA256 = int64(len(data)), hex.EncodeToString(sum[:])
		}
		entries = append(entries, record)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func dispatcherReadOnlyJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
