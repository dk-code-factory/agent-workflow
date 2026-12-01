package clirunner

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/dk-code-factory/agent-workflow/pkg/workflows"
)

func observeEffectSourceOpens(t *testing.T, name string) func() (int, error) {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if _, err := syscall.InotifyAddWatch(fd, name, syscall.IN_OPEN|syscall.IN_CLOSE_NOWRITE); err != nil {
		t.Fatal(err)
	}
	return func() (int, error) {
		opens := 0
		buffer := make([]byte, 64<<10)
		for {
			n, err := syscall.Read(fd, buffer)
			if err == syscall.EAGAIN {
				return opens, nil
			}
			if err != nil || n == 0 {
				return 0, fmt.Errorf("effect source observation failed: %d %v", n, err)
			}
			for offset := 0; offset < n; {
				mask := binary.NativeEndian.Uint32(buffer[offset+4:])
				length := binary.NativeEndian.Uint32(buffer[offset+12:])
				if mask&syscall.IN_Q_OVERFLOW != 0 {
					return 0, fmt.Errorf("effect source observation overflowed")
				}
				if mask&syscall.IN_OPEN != 0 {
					opens++
				}
				offset += syscall.SizeofInotifyEvent + int(length)
			}
		}
	}
}

func TestNativeExecutionActualEffectPathRestoresCaptureOncePerStep(t *testing.T) {
	for _, steps := range []int{3, 8} {
		t.Run(fmt.Sprintf("steps=%d", steps), func(t *testing.T) {
			e, store, probe, boundary, bound := actualEffectFixture(t, steps, 1<<20)
			run, err := e.Prepare(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
			if err != nil {
				t.Fatal(err)
			}
			_, snapshot, err := store.Load(t.Context(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			files, err := store.AssetBundlePath(snapshot.NativePlan.Source)
			if err != nil {
				t.Fatal(err)
			}
			drain := observeEffectSourceOpens(t, filepath.Join(files, "effect-resource.txt"))
			var counts []int
			boundary.after = func(call int) error {
				opens, err := drain()
				if err != nil {
					return err
				}
				counts = append(counts, opens)
				// Initial Resume/claim checks also verify the family. Between
				// subsequent actual effects exactly one fresh family restoration
				// verifies and reads the shared source: two opens, not eight.
				if call > 1 && opens != 2 {
					return fmt.Errorf("step %d repeated or skipped fresh source restoration: %d opens", call, opens)
				}
				return nil
			}
			done, err := e.Resume(t.Context(), run.ID, nil, false)
			if err != nil || done == nil || done.Status != workflows.RunStatusSucceeded || boundary.calls != steps || len(counts) != steps || probe.probe.providers != 0 {
				t.Fatal("actual multi-step recovery failed read bound", done, err, boundary.calls, counts)
			}
			t.Logf("actual Resume of %d command steps with 1 MiB capture: source opens before each effect %v; each subsequent step has one restoration (two payload opens)", steps, counts)
		})
	}
}

func TestNativeExecutionActualSourceCorruptionBetweenEffectsRejects(t *testing.T) {
	e, store, probe, boundary, bound := actualEffectFixture(t, 3, 1024)
	run, err := e.Prepare(t.Context(), workflows.RunRequest{Ref: bound.Entry, NativePlan: bound})
	if err != nil {
		t.Fatal(err)
	}
	_, snapshot, err := store.Load(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	files, err := store.AssetBundlePath(snapshot.NativePlan.Source)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(files, "effect-resource.txt")
	before, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	write := func(contents []byte) error {
		if err := os.Chmod(name, 0600); err != nil {
			return err
		}
		if err := os.WriteFile(name, contents, 0600); err != nil {
			return err
		}
		return os.Chmod(name, 0444)
	}
	boundary.after = func(call int) error {
		if call == 1 {
			changed := append([]byte(nil), before...)
			changed[0] ^= 1
			return write(changed)
		}
		return nil
	}
	result, err := e.Resume(t.Context(), run.ID, nil, false)
	if err == nil || result == nil || boundary.calls != 1 || probe.probe.providers != 0 {
		t.Fatal("previous effect's verification trusted corrupted source at the next effect", result, err, boundary.calls)
	}
	if err := write(before); err != nil {
		t.Fatal(err)
	}
	_, retained, err := store.Load(t.Context(), run.ID)
	if err != nil || !workflows.JSONValuesEqual(snapshot.NativePlan, retained.NativePlan) {
		t.Fatal("corruption rejection replaced original occurrence witness", err)
	}
}
