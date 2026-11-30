package plugins

import (
	"path/filepath"
	"testing"
)

// Canonicalize the owned temporary ancestor before supplying paths to code that
// deliberately rejects symlinks. Explicit adversarial links remain unresolved.
func canonicalPluginTempDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}
