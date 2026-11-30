//go:build !darwin

package plugins

import "os"

func createBuildDirectory(name string) error {
	return os.Mkdir(name, 0700)
}
