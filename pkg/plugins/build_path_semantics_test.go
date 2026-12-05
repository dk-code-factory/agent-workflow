package plugins

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDistributionUsesReservedSymlinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix symlink semantics")
	}
	root := canonicalPluginTempDir(t)
	caller, destination := filepath.Join(root, "caller"), filepath.Join(root, "destination")
	if err := os.Mkdir(caller, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(destination, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(destination, "child"), filepath.Join(caller, "link")); err != nil {
		t.Fatal(err)
	}
	// Preserve the authored symlink/.. sequence until the filesystem resolves it.
	output := caller + "/link/../output"
	if err := writeDistribution(output, map[string]file{"nested": {mode: os.ModeDir | 0755}, "nested/data": {mode: 0644, data: []byte("retained")}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(destination, "output/nested/data"))
	if err != nil || string(data) != "retained" {
		t.Fatal(string(data), err)
	}
	if _, err := os.Lstat(filepath.Join(caller, "output")); !os.IsNotExist(err) {
		t.Fatal("lexically cleaned foreign output was touched", err)
	}
}
