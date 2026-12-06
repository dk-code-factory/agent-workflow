//go:build linux

package process

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCapturedSourceMountKernelPrivateNamespace(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, shape := range []string{"readonly", "missing", "plain-directory", "writable", "descendant", "symlink"} {
		t.Run(shape, func(t *testing.T) {
			root := t.TempDir()
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "payload"), 0755) })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "podman", "unshare", "unshare", "--mount", "--propagation", "private", executable, "-test.run=^TestCapturedSourceMountNamespaceChild$", "-test.count=1")
			cmd.Env = append(os.Environ(), "ENGINE_SOURCE_MOUNT_TEST_ROOT="+root, "ENGINE_SOURCE_MOUNT_TEST_SHAPE="+shape)
			raw, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("real private kernel mount prerequisite/control failed (no skip): %v\n%s", err, raw)
			}
			if !bytes.Contains(raw, []byte("actual-kernel-check-complete:"+shape)) {
				t.Fatal("missing actual kernel observation", string(raw))
			}
		})
	}
}

func TestCapturedSourceMountNamespaceChild(t *testing.T) {
	root, shape := os.Getenv("ENGINE_SOURCE_MOUNT_TEST_ROOT"), os.Getenv("ENGINE_SOURCE_MOUNT_TEST_SHAPE")
	if root == "" {
		return
	}
	if os.Getuid() != 0 || !filepath.IsAbs(root) {
		t.Fatal("private mapped root required")
	}
	makeDir := func(path string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(path, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	makeDir(filepath.Join(root, "proc"), 0555)
	// Rootless /proc has locked child mounts; preserve them recursively rather
	// than attempting the unsupported partial bind in the private test root.
	if err := unix.Mount("/proc", filepath.Join(root, "proc"), "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		t.Fatal(err)
	}
	if shape != "missing" {
		source := filepath.Join(root, "payload")
		target := filepath.Join(root, "engine-captured-source")
		makeDir(source, 0555)
		if shape == "symlink" {
			if err := os.Symlink("/payload", target); err != nil {
				t.Fatal(err)
			}
		} else {
			makeDir(target, 0555)
			if shape != "plain-directory" {
				if shape == "descendant" {
					makeDir(filepath.Join(source, "child"), 0555)
				}
				if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
					t.Fatal(err)
				}
				if shape == "descendant" {
					if err := unix.Mount(source, filepath.Join(target, "child"), "", unix.MS_BIND, ""); err != nil {
						t.Fatal(err)
					}
				}
				if shape != "writable" {
					// A rootless remount must not clear inherited locked nosuid/
					// nodev restrictions. Adding noexec is harmless to this data fixture.
					if err := unix.Mount("", target, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
	if err := unix.Chroot(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir("/"); err != nil {
		t.Fatal(err)
	}
	err := CheckCapturedSourceMount()
	if (shape == "readonly") != (err == nil) {
		t.Fatalf("shape=%s actual kernel refusal=%v", shape, err)
	}
	fmt.Println("actual-kernel-check-complete:" + shape)
}

func TestCapturedSourceMountTableRefusesMalformedOversizedDuplicateAndForeignDevice(t *testing.T) {
	directory := &unix.Stat_t{Dev: unix.Mkdev(0, 5)}
	row := "1 0 0:5 / /engine-captured-source ro - tmpfs tmpfs rw\n"
	// Pure inputs exercise refusal paths only; a real kernel mount is the sole positive above.
	for name, raw := range map[string]string{
		"empty": "", "overflow": strings.Repeat("x", sourceMountInfoLimit+1), "truncated": strings.TrimSuffix(row, "\n"),
		"separator": strings.ReplaceAll(row, " - ", " | "), "duplicate": row + row, "device": strings.ReplaceAll(row, "0:5", "0:6"),
		"rw": strings.ReplaceAll(row, " ro ", " rw "), "descendant": row + "2 1 0:5 / /engine-captured-source/child ro - tmpfs tmpfs rw\n",
		"escape":           strings.ReplaceAll(row, "/engine-captured-source", "/engine-captured-source\\999"),
		"unknown-optional": strings.ReplaceAll(row, " ro - ", " ro unknown:1 - "),
	} {
		t.Run(name, func(t *testing.T) {
			if sourceMountInfo([]byte(raw), directory) == nil {
				t.Fatal("invalid mount table accepted")
			}
		})
	}
}
