//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// prepareTerminal only adapts an interactive standalone launch. Pipes retain
// their original descriptors and stream separation.
func prepareTerminal(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd) (func() error, error) {
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		if _, err := unix.IoctlGetTermios(terminalFD(f), unix.TCGETS); err != nil {
			return func() error { return nil }, nil
		}
	}
	// Distinct redirected terminals without a caller controlling terminal have
	// native input echo and independent stdout column state already. Keep those
	// descriptors: a fresh combined PTY cannot reconstruct either column, and
	// inventing a controlling terminal changes native /dev/tty behavior.
	input, inputErr := unix.IoctlGetInt(terminalFD(os.Stdin), unix.TIOCGDEV)
	output, outputErr := unix.IoctlGetInt(terminalFD(os.Stdout), unix.TIOCGDEV)
	if inputErr == nil && outputErr == nil && input != output {
		tty, err := os.OpenFile("/dev/tty", os.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		if tty != nil {
			_ = tty.Close()
		}
		if errors.Is(err, unix.ENXIO) {
			return watchTerminalInput(cancel, os.Stdin)
		}
	}
	return bridgeTerminal(ctx, cancel, cmd, os.Stdin, os.Stdout)
}

// Native terminal descriptors need no relay, but input loss still ends the
// invocation. Observe only lifetime events so the workload retains every byte.
func watchTerminalInput(cancel context.CancelFunc, input *os.File) (func() error, error) {
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fds := []unix.PollFd{{Fd: int32(terminalFD(input))}, {Fd: int32(terminalFD(wakeR)), Events: unix.POLLIN}}
		for {
			if _, err := unix.Poll(fds, -1); err == unix.EINTR {
				continue
			} else if fds[1].Revents != 0 {
				return // Normal completion joins the watcher without canceling.
			} else if err != nil || fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
				cancel()
				return
			}
		}
	}()
	var once sync.Once
	var finishErr error
	return func() error {
		once.Do(func() {
			finishErr = wakeW.Close()
			<-done
			finishErr = errors.Join(finishErr, wakeR.Close())
		})
		return finishErr
	}, nil
}

func openTerminal() (*os.File, *os.File, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	master := os.NewFile(uintptr(fd), "invocation-terminal")
	fail := func(err error) (*os.File, *os.File, error) { master.Close(); return nil, nil, err }
	if err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		return fail(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		return fail(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return fail(err)
	}
	return master, slave, nil
}

// terminalSink uses only authority already held by the caller. A readable tty
// alone need not permit writes, even though its native kernel can emit echo.
func terminalSink(device int, aliases ...*os.File) (sink *os.File, owned bool) {
	matches := func(file *os.File) bool {
		if file == nil {
			return false
		}
		fd := terminalFD(file)
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_ACCMODE == unix.O_RDONLY {
			return false
		}
		actual, err := unix.IoctlGetInt(fd, unix.TIOCGDEV)
		return err == nil && actual == device
	}
	for _, file := range aliases {
		if matches(file) {
			return file, false
		}
	}
	paths := []string{"/dev/tty", fmt.Sprintf("/proc/self/fd/%d", terminalFD(aliases[0]))}
	for _, path := range paths {
		file, err := os.OpenFile(path, os.O_WRONLY|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		if matches(file) {
			return file, true
		}
		file.Close()
	}
	return nil, false
}

// The caller's controlling terminal must also be stdin: otherwise /dev/tty
// output cannot safely move from the existing combined relay to the input sink.
func terminalControlsInput(device int) bool {
	file, err := os.OpenFile("/dev/tty", os.O_RDONLY|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	actual, err := unix.IoctlGetInt(terminalFD(file), unix.TIOCGDEV)
	return err == nil && actual == device
}

// bridgeTerminal owns only its new PTY. The caller's saved termios is restored
// before returning to the shell, including launch errors and handled signals.
func bridgeTerminal(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, input, output *os.File) (func() error, error) {
	saved, err := unix.IoctlGetTermios(terminalFD(input), unix.TCGETS)
	if err != nil {
		return nil, err
	}
	savedOutput, outputErr := unix.IoctlGetTermios(terminalFD(output), unix.TCGETS)
	outputDevice, outputDeviceErr := unix.IoctlGetInt(terminalFD(output), unix.TIOCGDEV)
	inputDevice, inputDeviceErr := unix.IoctlGetInt(terminalFD(input), unix.TIOCGDEV)
	distinctOutput := outputDeviceErr == nil && inputDeviceErr == nil && outputDevice != inputDevice
	var sink *os.File
	var ownedSink bool
	if distinctOutput && terminalControlsInput(inputDevice) {
		diagnostics, _ := cmd.Stderr.(*os.File)
		sink, ownedSink = terminalSink(inputDevice, input, diagnostics)
	}
	directOutput := sink != nil
	closeSink := func() {
		if ownedSink {
			sink.Close()
		}
	}
	master, slave, err := openTerminal()
	if err != nil {
		closeSink()
		return nil, err
	}
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		master.Close()
		slave.Close()
		closeSink()
		return nil, err
	}
	fail := func(err error) (func() error, error) {
		master.Close()
		slave.Close()
		wakeR.Close()
		wakeW.Close()
		closeSink()
		return nil, err
	}
	// Input discipline comes from stdin, output processing from stdout. The
	// workload may change its private terminal's modes while it runs.
	inner := *saved
	if outputErr == nil && !directOutput {
		inner.Oflag = savedOutput.Oflag
	}
	if err = unix.IoctlSetTermios(terminalFD(slave), unix.TCSETS, &inner); err != nil {
		return fail(err)
	}
	resize := func() {
		if size, e := unix.IoctlGetWinsize(terminalFD(input), unix.TIOCGWINSZ); e == nil {
			_ = unix.IoctlSetWinsize(terminalFD(master), unix.TIOCSWINSZ, size)
		}
	}
	resize()
	raw := *saved
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	if directOutput {
		raw.Oflag &^= unix.OPOST
	}
	raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
	restoreModes := func() error {
		var restoreErr error
		if err := unix.IoctlSetTermios(terminalFD(input), unix.TCSETS, saved); err != nil {
			restoreErr = fmt.Errorf("restore caller input terminal: %w", err)
		}
		if outputErr == nil {
			if err := unix.IoctlSetTermios(terminalFD(output), unix.TCSETS, savedOutput); err != nil {
				restoreErr = errors.Join(restoreErr, fmt.Errorf("restore caller output terminal: %w", err))
			}
		}
		return restoreErr
	}
	rollback := func(err error) (func() error, error) {
		return fail(errors.Join(err, restoreModes()))
	}
	if err = unix.IoctlSetTermios(terminalFD(input), unix.TCSETS, &raw); err != nil {
		return rollback(err)
	}
	if outputErr == nil && !directOutput {
		// Read after setting input raw: stdin and stdout may be aliases of
		// one terminal. Disable only outer output processing in either case.
		relayOutput, err := unix.IoctlGetTermios(terminalFD(output), unix.TCGETS)
		if err != nil {
			return rollback(err)
		}
		relayOutput.Oflag &^= unix.OPOST
		if err := unix.IoctlSetTermios(terminalFD(output), unix.TCSETS, relayOutput); err != nil {
			return rollback(err)
		}
	}
	// Distinct stdout keeps its native flags and existing kernel column state.
	// Echo and /dev/tty stay on the input tty, using a proved caller writer.
	cmd.Stdin, cmd.Stdout = slave, slave
	stderrDevice := outputDevice
	if directOutput {
		cmd.Stdout = output
		stderrDevice = inputDevice
	} else {
		sink = output
	}
	if diagnostics, ok := cmd.Stderr.(*os.File); ok && outputDeviceErr == nil {
		diagnosticDevice, err := unix.IoctlGetInt(terminalFD(diagnostics), unix.TIOCGDEV)
		if err == nil && diagnosticDevice == stderrDevice {
			cmd.Stderr = slave
		}
	}
	cmd.Env = append(cmd.Environ(), "AGENT_WORKFLOW_NETWORK_TERMINAL=1")
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGWINCH)
	done := make(chan struct{})
	inputDone := make(chan struct{})
	outputDone := make(chan error, 1)
	resizeDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		fds := []unix.PollFd{{Fd: int32(terminalFD(input)), Events: unix.POLLIN}, {Fd: int32(terminalFD(wakeR)), Events: unix.POLLIN}}
		buf := make([]byte, 4096)
		for {
			if _, e := unix.Poll(fds, -1); e == unix.EINTR {
				continue
			} else if fds[1].Revents != 0 {
				return // Normal restoration wakes the input relay without canceling.
			} else if e != nil || fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
				cancel()
				return
			}
			if fds[0].Revents&unix.POLLIN != 0 {
				n, e := unix.Read(terminalFD(input), buf)
				if e == unix.EINTR || e == unix.EAGAIN {
					continue
				}
				if e != nil || n == 0 {
					cancel()
					return
				}
				if e = terminalInput(master, wakeR, buf[:n]); e != nil {
					select {
					case <-done: // Restoration owns this wakeup.
					default:
						cancel()
					}
					return
				}
			}
		}
	}()
	go func() {
		_, err := io.Copy(sink, terminalOutput{master})
		outputDone <- err
		if err != nil {
			cancel()
		}
	}()
	go func() {
		defer close(resizeDone)
		for {
			select {
			case <-signals:
				resize()
			case <-done:
				return
			}
		}
	}()
	var once sync.Once
	var restoreErr error
	return func() error {
		once.Do(func() {
			signal.Stop(signals)
			close(done)
			<-resizeDone
			wakeW.Close()
			<-inputDone
			wakeR.Close()
			// Restore caller keyboard controls before a potentially blocked
			// drain. Shared output must still bypass outer processing; only
			// proved distinct input keeps its original output modes now.
			inputModes := *saved
			if directOutput || (outputErr == nil && !distinctOutput) {
				inputModes.Oflag &^= unix.OPOST
			}
			if err := unix.IoctlSetTermios(terminalFD(input), unix.TCSETS, &inputModes); err != nil {
				restoreErr = fmt.Errorf("restore caller input terminal: %w", err)
			}
			slave.Close()
			// Closing the final slave drains buffered output before EIO on
			// the master. Guardian cleanup has already closed remote copies.
			var drainErr error
			select {
			case drainErr = <-outputDone:
			case <-ctx.Done():
				// Allow a responsive consumer to finish even when cancellation
				// preceded the final EOF. Only cancellation bounds this wait;
				// ordinary output backpressure must never truncate success.
				timer := time.NewTimer(time.Second)
				defer timer.Stop()
				select {
				case drainErr = <-outputDone:
				case <-timer.C:
					// Prefer a completed drain at the deadline, too. Closing
					// master cannot interrupt a caller writer.
					select {
					case drainErr = <-outputDone:
					default:
						drainErr = ctx.Err()
					}
				}
			}
			if drainErr != nil {
				restoreErr = errors.Join(restoreErr, fmt.Errorf("drain terminal output: %w", drainErr))
			}
			master.Close()
			closeSink()
			restoreErr = errors.Join(restoreErr, restoreModes())
		})
		return restoreErr
	}, nil
}

// Linux PTYs report EIO when their final slave closes. Normalize only reads:
// an EIO from the caller output is a failed drain, not a terminal EOF.
type terminalOutput struct{ file *os.File }

func (r terminalOutput) Read(p []byte) (int, error) {
	n, err := r.file.Read(p)
	if errors.Is(err, unix.EIO) {
		err = io.EOF
	}
	return n, err
}

func terminalInput(master, wake *os.File, data []byte) error {
	fds := []unix.PollFd{{Fd: int32(terminalFD(master)), Events: unix.POLLOUT}, {Fd: int32(terminalFD(wake)), Events: unix.POLLIN}}
	for len(data) != 0 {
		if _, err := unix.Poll(fds, -1); err == unix.EINTR {
			continue
		} else if err != nil {
			return err
		}
		if fds[1].Revents != 0 || fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
			return io.EOF
		}
		n, err := unix.Write(terminalFD(master), data)
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// SyscallConn avoids File.Fd switching the PTY into blocking mode, which would
// prevent lifetime cancellation while a workload stops consuming input.
func terminalFD(f *os.File) int {
	fd := -1
	if raw, err := f.SyscallConn(); err == nil {
		_ = raw.Control(func(value uintptr) { fd = int(value) })
	}
	return fd
}
