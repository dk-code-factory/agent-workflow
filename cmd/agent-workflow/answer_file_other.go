//go:build !linux && !darwin

package main

import (
	"context"
	"io"
	"os"
)

func openAnswerFile(path string) (*os.File, error) { return os.Open(path) }
func readAnswerFile(ctx context.Context, file *os.File) ([]byte, error) {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = file.Close(); close(done) })
	defer func() {
		if !stop() {
			<-done
		}
	}()
	return io.ReadAll(io.LimitReader(file, (1<<20)+1))
}
