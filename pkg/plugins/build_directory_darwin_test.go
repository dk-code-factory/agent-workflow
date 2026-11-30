package plugins

import (
	"os"
	"path/filepath"
	"testing"
)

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
