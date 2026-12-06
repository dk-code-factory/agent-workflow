//go:build linux || darwin

package runtimeexec

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestHeartbeatStartupCadenceIsBounded(t *testing.T) {
	for _, tc := range []struct{ elapsed, want time.Duration }{
		{0, 25 * time.Millisecond}, {3*time.Second - time.Nanosecond, 25 * time.Millisecond},
		{3 * time.Second, 250 * time.Millisecond}, {time.Hour, 250 * time.Millisecond},
	} {
		if got := heartbeatPeriod(tc.elapsed); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ticks := make(chan time.Time)
	written := make(chan struct{})
	joined := make(chan struct{})
	var elapsed atomic.Int64
	var count atomic.Int64
	count.Store(1) // The synchronous original write.
	var resets []time.Duration
	go func() {
		defer close(joined)
		runHeartbeat(ctx, func() error { count.Add(1); written <- struct{}{}; return nil }, func() time.Duration { return time.Duration(elapsed.Load()) }, containerHeartbeatStartupPeriod, ticks, func(d time.Duration) { resets = append(resets, d) })
	}()
	for n := 1; n <= 120; n++ {
		elapsed.Store(int64(time.Duration(n) * 25 * time.Millisecond))
		ticks <- time.Time{}
		<-written
	}
	t.Logf("startup writes including original=%d; fixed cutoff=%s; steady period=%s", count.Load(), containerHeartbeatStartupWindow, containerHeartbeatPeriod)
	if count.Load() != 121 {
		t.Fatal("startup write budget", count.Load())
	}
	// A late delivered tick switches once rather than replaying missed periods.
	elapsed.Store(int64(time.Hour))
	ticks <- time.Time{}
	<-written
	elapsed.Store(int64(time.Hour + 250*time.Millisecond))
	ticks <- time.Time{}
	<-written
	cancel()
	<-joined
	if count.Load() != 123 || len(resets) != 1 || resets[0] != 250*time.Millisecond {
		t.Fatal(count.Load(), resets)
	}
}

func TestHeartbeatLateStartAndCutoffKeepSteadyCadence(t *testing.T) {
	for _, initial := range []time.Duration{containerHeartbeatStartupPeriod, containerHeartbeatPeriod} {
		ctx, cancel := context.WithCancel(t.Context())
		ticks := make(chan time.Time)
		done := make(chan struct{})
		written := make(chan struct{})
		resets := []time.Duration{}
		go func() {
			defer close(done)
			runHeartbeat(ctx, func() error { written <- struct{}{}; return nil }, func() time.Duration { return 4 * time.Second }, initial, ticks, func(d time.Duration) { resets = append(resets, d) })
		}()
		ticks <- time.Time{}
		<-written
		cancel()
		<-done
		if initial == containerHeartbeatStartupPeriod && (len(resets) != 1 || resets[0] != containerHeartbeatPeriod) || initial == containerHeartbeatPeriod && len(resets) != 0 {
			t.Fatal(initial, resets)
		}
	}
}

func TestHeartbeatCancellationAndWriteFailureJoin(t *testing.T) {
	for _, mode := range []string{"cancel-before-tick", "cancel-in-write", "write-failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ticks := make(chan time.Time, 1)
			entered := make(chan struct{})
			release := make(chan struct{})
			done := make(chan struct{})
			var writes atomic.Int64
			if mode == "cancel-before-tick" {
				cancel()
				ticks <- time.Time{}
			}
			go func() {
				defer close(done)
				runHeartbeat(ctx, func() error {
					writes.Add(1)
					close(entered)
					if mode == "cancel-in-write" {
						<-release
					}
					return errors.New("fixture write failure")
				}, func() time.Duration { return 0 }, containerHeartbeatStartupPeriod, ticks, func(time.Duration) { t.Error("unexpected reset") })
			}()
			if mode != "cancel-before-tick" {
				ticks <- time.Time{}
				<-entered
			}
			if mode == "cancel-in-write" {
				cancel()
				select {
				case <-done:
					t.Fatal("stop escaped active write")
				default:
				}
				close(release)
			}
			<-done
			want := int64(1)
			if mode == "cancel-before-tick" {
				want = 0
			}
			if writes.Load() != want {
				t.Fatal(writes.Load())
			}
		})
	}
}

func TestHeartbeatAtomicLeaseAndStopPreserveOwner(t *testing.T) {
	root := t.TempDir()
	uid, gid := os.Getuid(), os.Getgid()
	i := &Invocation{dir: root, Record: Record{Token: "original"}, lifetimeUID: &uid, lifetimeGID: &gid}
	if err := i.StartHeartbeat(); err != nil {
		t.Fatal(err)
	}
	defer i.StopHeartbeat()
	read := func() uint64 {
		raw, err := os.ReadFile(filepath.Join(root, "lease"))
		if err != nil {
			t.Fatal(err)
		}
		var v struct {
			Token    string `json:"token"`
			Sequence uint64 `json:"sequence"`
		}
		if json.Unmarshal(raw, &v) != nil || v.Token != "original" || v.Sequence == 0 {
			t.Fatal(string(raw))
		}
		info, err := os.Stat(filepath.Join(root, "lease"))
		if err != nil {
			t.Fatal(err)
		}
		owner := info.Sys().(*syscall.Stat_t)
		if info.Mode().Perm() != 0600 || int(owner.Uid) != uid || int(owner.Gid) != gid {
			t.Fatal(info.Mode(), owner.Uid, owner.Gid)
		}
		return v.Sequence
	}
	_ = read()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for read() < 2 {
		select {
		case <-deadline.C:
			t.Fatal("live lease never rotated")
		case <-poll.C:
		}
	}
	var stops sync.WaitGroup
	for range 8 {
		stops.Go(i.StopHeartbeat)
	}
	stops.Wait()
	last := read()
	time.Sleep(60 * time.Millisecond)
	if read() != last {
		t.Fatal("lease changed after joined stop")
	}
}

func TestHeartbeatInitialFilesystemFailureClosesJoin(t *testing.T) {
	for _, name := range []string{"lease.partial", "lease"} {
		t.Run(name, func(t *testing.T) {
			i := &Invocation{dir: t.TempDir(), Record: Record{Token: "original"}}
			if err := os.Mkdir(filepath.Join(i.dir, name), 0700); err != nil {
				t.Fatal(err)
			}
			var storage *StorageError
			if err := i.StartHeartbeat(); !errors.As(err, &storage) {
				t.Fatal(err)
			}
			i.StopHeartbeat()
		})
	}
}

func TestHeartbeatRotationFailureStopsWithoutRenewingLease(t *testing.T) {
	i := &Invocation{dir: t.TempDir(), Record: Record{Token: "original"}}
	if err := i.StartHeartbeat(); err != nil {
		t.Fatal(err)
	}
	defer i.StopHeartbeat()
	deadline := time.Now().Add(time.Second)
	for {
		err := os.Mkdir(filepath.Join(i.dir, "lease.partial"), 0700)
		if err == nil {
			break
		}
		if !os.IsExist(err) || time.Now().After(deadline) {
			t.Fatal(err)
		}
		// A replacement already in progress may briefly own its temporary name.
		time.Sleep(time.Millisecond)
	}
	select {
	case <-i.heartbeatDone:
	case <-time.After(time.Second):
		t.Fatal("failed writer did not join")
	}
	before, err := os.ReadFile(filepath.Join(i.dir, "lease"))
	if err != nil {
		t.Fatal(err)
	}
	i.StopHeartbeat()
	after, err := os.ReadFile(filepath.Join(i.dir, "lease"))
	if err != nil || string(after) != string(before) {
		t.Fatal(err, string(before), string(after))
	}
}

func TestHeartbeatStopJoinsStartupAndSteadyWrites(t *testing.T) {
	for _, elapsed := range []time.Duration{0, 4 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ticks := make(chan time.Time)
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			i := &Invocation{stopHeartbeat: cancel, heartbeatDone: done}
			go func() {
				defer close(done)
				runHeartbeat(ctx, func() error { close(entered); <-release; return nil }, func() time.Duration { return elapsed }, heartbeatPeriod(elapsed), ticks, func(time.Duration) { t.Error("unexpected cadence reset") })
			}()
			ticks <- time.Time{}
			<-entered
			stopped := make(chan struct{})
			go func() { i.StopHeartbeat(); close(stopped) }()
			<-ctx.Done()
			select {
			case <-stopped:
				t.Fatal("StopHeartbeat returned before owned write joined")
			default:
			}
			close(release)
			<-stopped
			i.StopHeartbeat()
		})
	}
}
