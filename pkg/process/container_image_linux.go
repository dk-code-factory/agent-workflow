//go:build linux

package process

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// A managed container executes the held image, rather than reopening a checked
// pathname. The immutable image supplies libraries; this is not a claim about
// an untrusted image owner or native filesystem isolation.
func containerWorkloadCommand(ctx context.Context, argv []string) (*exec.Cmd, func(), []int, error) {
	noop := func() {}
	if len(argv) == 0 {
		return nil, noop, nil, fmt.Errorf("missing container workload")
	}
	if argv[0] != "__managed_image_v1" {
		return exec.CommandContext(ctx, argv[0], argv[1:]...), noop, nil, nil
	}
	if len(argv) < 5 || argv[3] != ManagedContainerImage || len(argv[1]) != 64 || strings.Trim(argv[1], "0123456789abcdef") != "" {
		return nil, noop, nil, fmt.Errorf("invalid managed container image identity")
	}
	size, err := strconv.ParseInt(argv[2], 10, 64)
	if err != nil || size <= 0 || size > 1<<30 {
		return nil, noop, nil, fmt.Errorf("invalid managed container image size")
	}
	file, err := openContainerImage(argv[3], argv[1], size)
	if err != nil {
		return nil, noop, nil, err
	}
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3", argv[4:]...)
	cmd.ExtraFiles = []*os.File{file}
	return cmd, func() { file.Close() }, []int{3}, nil
}

func openContainerImage(path, expected string, size int64) (*os.File, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, &managedContainerAliasError{digest: expected, size: size, cause: err}
		}
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "managed-container-image")
	fail := func(err error) (*os.File, error) { file.Close(); return nil, err }
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != size || info.Mode().Perm()&0111 == 0 {
		return fail(fmt.Errorf("managed container image is not its retained regular executable"))
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, (1<<30)+1))
	if err != nil || n != size || hex.EncodeToString(hash.Sum(nil)) != expected {
		return fail(fmt.Errorf("managed container image digest differs"))
	}
	return file, nil
}
