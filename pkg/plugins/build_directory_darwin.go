package plugins

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/dk-code-factory/agent-workflow/pkg/process"

	"golang.org/x/sys/unix"
)

func createBuildDirectory(name string) error {
	// Darwin's event-only open still requires owner read permission. Create
	// with usable owner bits in a child whose umask cannot affect other work.
	// Plain mkdir applies this mask atomically; -m would chmod a pathname after
	// creation and -p would accept an existing destination.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Preserve the kernel's symlink/.. resolution used by the later ownership
	// checks. The option delimiter protects leading dashes without cleaning name.
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `umask 077; exec /bin/mkdir -- "$1"`, "mkdir", name)
	cmd.Env = []string{"LC_ALL=C"}
	cmd.WaitDelay = time.Second
	cleanup, err := process.Supervise(cmd)
	if err != nil {
		return err
	}
	defer cleanup()
	// Plain mkdir emits no stdout. Output retains bounded stderr in ExitError
	// (a 32 KiB prefix and suffix), preserving the filesystem's actual cause.
	if _, err := cmd.Output(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			if diagnostic := strings.TrimSpace(string(exit.Stderr)); diagnostic != "" {
				err = fmt.Errorf("%w: %s", err, diagnostic)
			}
		}
		// A lost child result cannot establish ownership. Leave any unreceipted
		// destination untouched rather than guessing that this attempt made it.
		return fmt.Errorf("create build directory %s: %w; any unreceipted output is retained for inspection", name, err)
	}
	return nil
}

func permitBuildDirectory(name string, expected fs.FileInfo) error {
	// Creation supplied owner read permission without changing the parent mask.
	f, err := os.OpenFile(name, unix.O_EVTONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(expected, info) {
		return fmt.Errorf("%s changed identity; directory permissions retained", name)
	}
	return f.Chmod(0700)
}
