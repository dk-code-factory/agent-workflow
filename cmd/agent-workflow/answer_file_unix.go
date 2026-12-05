//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func openAnswerFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
}

// This command exclusively reads its input descriptor. Poll in bounded intervals
// and use nonblocking reads so neither an inherited pipe nor a FIFO can defeat
// cancellation. Restore the caller's descriptor flags before returning.
func readAnswerFile(ctx context.Context, file *os.File) (raw []byte, returned error) {
	connection, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	var fd, flags int
	var setupErr error
	if err = connection.Control(func(descriptor uintptr) {
		fd = int(descriptor)
		flags, setupErr = unix.FcntlInt(descriptor, unix.F_GETFL, 0)
		if setupErr == nil {
			_, setupErr = unix.FcntlInt(descriptor, unix.F_SETFL, flags|unix.O_NONBLOCK)
		}
	}); err != nil || setupErr != nil {
		return nil, errors.Join(err, setupErr)
	}
	defer func() {
		var restoreErr error
		err := connection.Control(func(descriptor uintptr) { _, restoreErr = unix.FcntlInt(descriptor, unix.F_SETFL, flags) })
		returned = errors.Join(returned, err, restoreErr)
		runtime.KeepAlive(file)
	}()
	buffer := make([]byte, 4096)
	for len(raw) <= 1<<20 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ready := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		count, err := unix.Poll(ready, 50)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if count == 0 {
			continue
		}
		size := min(len(buffer), (1<<20)+1-len(raw))
		n, err := unix.Read(fd, buffer[:size])
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return raw, nil
		}
		raw = append(raw, buffer[:n]...)
	}
	return raw, nil
}
