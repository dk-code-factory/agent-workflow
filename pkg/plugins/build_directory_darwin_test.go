package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDarwinBuildDirectoryPreservesSymlinkParentSemantics(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		absolute bool
		existing bool
	}{
		{"relative-existing", false, true},
		{"absolute-existing", true, true},
		{"relative-new", false, false},
		{"absolute-new", true, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := canonicalPluginTempDir(t)
			caller, destination := filepath.Join(root, "C"), filepath.Join(root, "D")
			if err := os.Mkdir(caller, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(destination, "child"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(destination, "child"), filepath.Join(caller, "link")); err != nil {
				t.Fatal(err)
			}
			foreign := filepath.Join(destination, "output")
			var before os.FileInfo
			const retained = "unrelated retained bytes"
			if scenario.existing {
				if err := os.Mkdir(foreign, 0751); err != nil {
					t.Fatal(err)
				}
				put(t, foreign, "retained", retained)
				if err := os.Chmod(foreign, 0751); err != nil {
					t.Fatal(err)
				}
				var err error
				before, err = os.Lstat(foreign)
				if err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(caller)
			// Do not Join or Clean: the kernel must resolve link before "..".
			name := "link/../output"
			if scenario.absolute {
				name = caller + "/" + name
			}
			var created []createdPath
			err := reserveBuildDirectory(name, &created)
			t.Logf("reservation error=%v receipts=%d", err, len(created))
			if scenario.existing {
				if err == nil || len(created) != 0 {
					t.Errorf("accepted or claimed a foreign directory: %v %+v", err, created)
				}
				after, statErr := os.Lstat(foreign)
				if statErr != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
					t.Errorf("changed foreign inode or mode: before=%v after=%v error=%v", before, after, statErr)
				}
				if data, readErr := os.ReadFile(filepath.Join(foreign, "retained")); readErr != nil || string(data) != retained {
					t.Errorf("changed foreign bytes: %q %v", data, readErr)
				}
			} else {
				info, statErr := os.Lstat(foreign)
				if err != nil || len(created) != 1 || statErr != nil || !info.IsDir() || info.Mode().Perm() != 0700 || !os.SameFile(created[0].info, info) {
					t.Errorf("failed to reserve the kernel-resolved destination: receipts=%+v info=%v error=%v stat=%v", created, info, err, statErr)
				}
			}
			if _, statErr := os.Lstat(filepath.Join(caller, "output")); !os.IsNotExist(statErr) {
				t.Errorf("created the lexically cleaned destination: %v", statErr)
			}
		})
	}
}

func TestDarwinBuildDirectoryFailureDiagnostics(t *testing.T) {
	for _, scenario := range []string{"existing", "missing-parent", "permission"} {
		t.Run(scenario, func(t *testing.T) {
			root := canonicalPluginTempDir(t)
			name, want := filepath.Join(root, "output"), "File exists"
			switch scenario {
			case "existing":
				if err := os.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			case "missing-parent":
				name, want = filepath.Join(root, "missing", "output"), "No such file or directory"
			case "permission":
				if os.Geteuid() == 0 {
					t.Skip("owner permission denial requires an unprivileged user")
				}
				parent := filepath.Join(root, "readonly")
				if err := os.Mkdir(parent, 0500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(parent, 0700); err != nil {
						t.Error(err)
					}
				})
				name, want = filepath.Join(parent, "output"), "Permission denied"
			}
			var created []createdPath
			err := reserveBuildDirectory(name, &created)
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), name) {
				t.Fatalf("lost filesystem cause %q for %s: %v", want, name, err)
			}
			if len(created) != 0 {
				t.Fatal("claimed an unsuccessful reservation", created)
			}
			if scenario != "existing" {
				if _, err := os.Lstat(name); !os.IsNotExist(err) {
					t.Fatal("failed creation left an output", err)
				}
			}
		})
	}
}

func TestDarwinBuildDirectoryCreationIsPrivateAndIsolated(t *testing.T) {
	root := canonicalPluginTempDir(t)
	t.Chdir(root)
	put(t, root, "hostile.sh", "printf injected > injected\n")
	for _, key := range []string{"ENV", "BASH_ENV"} {
		t.Setenv(key, filepath.Join(root, "hostile.sh"))
	}
	t.Setenv("BASH_FUNC_mkdir%%", "() { printf injected > injected; }")
	t.Setenv("PATH", "")
	for _, name := range []string{"relative output", "-leading-dash"} {
		var created []createdPath
		if err := reserveBuildDirectory(name, &created); err != nil {
			t.Fatal(err)
		}
		if len(created) != 1 {
			t.Fatal("missing creation receipt", created)
		}
		info, err := os.Lstat(name)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || !os.SameFile(created[0].info, info) {
			t.Fatalf("directory was not privately reserved: %v %v", info, err)
		}
	}
	if _, err := os.Stat("injected"); !os.IsNotExist(err) {
		t.Fatal("creation imported caller shell settings", err)
	}
	for _, kind := range []string{"directory", "file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			name := filepath.Join(root, "existing-"+kind)
			switch kind {
			case "directory":
				if err := os.Mkdir(name, 0755); err != nil {
					t.Fatal(err)
				}
			case "file":
				put(t, root, "existing-file", "preserve")
			case "symlink":
				if err := os.Symlink(filepath.Join(root, "relative output"), name); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			var created []createdPath
			if err := reserveBuildDirectory(name, &created); err == nil || len(created) != 0 {
				t.Fatalf("accepted or claimed existing destination: %v %+v", err, created)
			}
			after, err := os.Lstat(name)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
				t.Fatal("changed an existing destination", before, after, err)
			}
		})
	}
}
