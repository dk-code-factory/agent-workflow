package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
