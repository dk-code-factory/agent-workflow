package runtimeexec

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Both container launchers mask controller-private paths exposed by a workspace
// bind. Explicit per-invocation state and lifetime binds remain separate.
func privateWorkspacePaths(workspace string, directories ...string) ([]string, error) {
	private := map[string]bool{}
	for _, directory := range directories {
		if directory == "" {
			continue
		}
		absolute, err := filepath.Abs(directory)
		if err != nil {
			return nil, err
		}
		if real, err := filepath.EvalSymlinks(absolute); err == nil {
			absolute = real
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		rel, err := filepath.Rel(workspace, absolute)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if rel == "." {
			return nil, fmt.Errorf("workspace cannot be the engine state directory")
		}
		if _, err := os.Lstat(absolute); err == nil {
			private[filepath.ToSlash(filepath.Join("/workspace", rel))] = true
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	paths := []string{}
	for target := range private {
		covered := false
		for ancestor := range private {
			if ancestor != target && strings.HasPrefix(target, ancestor+"/") {
				covered = true
				break
			}
		}
		if !covered {
			paths = append(paths, target)
		}
	}
	sort.Strings(paths)
	return paths, nil
}
