//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package process

import (
	"os"
	"os/exec"
	"syscall"
)

// Configure gives a command its own process group and cancels only its direct
// child through os.Process, which synchronizes signals with reaping.
//
// Deprecated: use Supervise and its cleanup function when descendants must be
// owned. A numeric process-group signal cannot safely race with Cmd.Wait.
func Configure(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return cmd.Process.Kill()
	}
}
