//go:build linux

package podmanidentity

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func init() {
	if len(os.Args) < 2 || os.Args[1] != Mode {
		return
	}
	if len(os.Args) != 2 || probe() != nil {
		os.Exit(125)
	}
	os.Exit(0)
}

func MonotonicNS() (int64, error) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		return 0, err
	}
	return now.Nano(), nil
}

func Birth(pid int) (uint64, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 {
		return 0, fmt.Errorf("invalid identity process record")
	}
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 20 {
		return 0, fmt.Errorf("incomplete identity process record")
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

func probe() error {
	// FD0 holds the executable image across Podman's rootless re-exec. Only
	// the fixed inherited FD2 socket carries authorization and lifetime.
	control := os.NewFile(2, "identity-control")
	birth, err := Birth(os.Getpid())
	if err != nil {
		return err
	}
	// These public coordinates carry no authority. The parent checks its
	// live kernel image and ownership before sending any nonce or deadline.
	if err = Write(os.Stdout, Opening{1, "opening", os.Getpid(), birth}); err != nil {
		return err
	}
	limited := &io.LimitedReader{R: control, N: MaxBytes + 1}
	r := bufio.NewReaderSize(limited, MaxBytes+1)
	var hello Hello
	if err := Read(r, &hello); err != nil {
		return err
	}
	if hello.Version != 1 || hello.Kind != "hello" || len(hello.Nonce) != 64 {
		return fmt.Errorf("invalid identity hello")
	}
	if _, err := hex.DecodeString(hello.Nonce); err != nil {
		return err
	}
	now, err := MonotonicNS()
	if err != nil || hello.End <= now {
		return fmt.Errorf("identity end expired")
	}
	// No fresh allowance: EOF/owner loss or this original conservative end ends
	// the whole fixed child, including a blocked protocol read/write.
	go func() {
		time.Sleep(time.Duration(hello.End - now))
		os.Exit(125)
	}()
	if err = Write(os.Stdout, Ready{1, "ready", hello.Nonce, os.Getpid(), birth}); err != nil {
		return err
	}
	var ack Ack
	if err = Read(r, &ack); err != nil || ack != (Ack{1, "read", hello.Nonce}) {
		return fmt.Errorf("identity read authorization missing")
	}
	root := os.Getenv("CONTAINERS_GRAPHROOT")
	runroot := os.Getenv("CONTAINERS_RUNROOT")
	if root == "" || !filepath.IsAbs(root) || runroot == "" || !filepath.IsAbs(runroot) {
		return fmt.Errorf("identity graph root is not absolute")
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		return fmt.Errorf("identity hostname unavailable")
	}
	if err = Write(os.Stdout, Result{1, "identity", hello.Nonce, host, filepath.Clean(root)}); err != nil {
		return err
	}
	if err = Read(r, &ack); err != nil || ack != (Ack{1, "finish", hello.Nonce}) {
		return fmt.Errorf("identity completion missing")
	}
	if _, err = r.ReadByte(); err != io.EOF || limited.N <= 0 {
		return fmt.Errorf("identity input not closed")
	}
	return nil
}
