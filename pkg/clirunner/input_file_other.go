//go:build !unix

package clirunner

import "os"

func openInputFile(path string) (*os.File, error) { return os.Open(path) }
