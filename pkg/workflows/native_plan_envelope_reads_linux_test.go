package workflows

import (
	"encoding/binary"
	"fmt"
	"path/filepath"
	"syscall"
	"testing"
)

// Observe real owned file opens without a production hook, global counter or
// elapsed-time threshold. Watching closes too prevents inotify from coalescing
// consecutive reads of one file into a single identical unread open event.
func TestNativeEnvelopeSharedSourceReadsDoNotScaleWithFamily(t *testing.T) {
	for _, count := range []int{2, 8} {
		t.Run(fmt.Sprintf("children=%d", count), func(t *testing.T) {
			_, store, _, run, snap := nativeEnvelopeOrderedFixture(t, count, 1<<20)
			fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { syscall.Close(fd) })
			watch := func(bundle *AssetBundle, file string) int {
				t.Helper()
				directory, err := store.assetBundleDirectory(bundle)
				if err != nil {
					t.Fatal(err)
				}
				wd, err := syscall.InotifyAddWatch(fd, filepath.Join(directory, "files", file), syscall.IN_OPEN|syscall.IN_CLOSE_NOWRITE)
				if err != nil {
					t.Fatal(err)
				}
				return wd
			}
			source := watch(snap.NativePlan.Source, "large-captured-resource.txt")
			record := watch(snap.NativePlan.Record, "native-plan.json")
			witnesses := []int{watch(snap.NativePlan.Occurrence, "native-occurrence.json")}
			for i := 0; i < count; i++ {
				childID := iterationChildID(run.ID, "call", fmt.Sprintf("item-%d", i), 1)
				_, child, _, err := store.loadNativePlanCheckpoint(t.Context(), childID)
				if err != nil {
					t.Fatal(err)
				}
				witnesses = append(witnesses, watch(child.NativePlan.Occurrence, "native-occurrence.json"))
			}
			for load := 0; load < 2; load++ {
				if _, _, err := store.Load(t.Context(), run.ID); err != nil {
					t.Fatal(err)
				}
				opens := map[int]int{}
				buffer := make([]byte, 64<<10)
				for {
					n, err := syscall.Read(fd, buffer)
					if err == syscall.EAGAIN {
						break
					}
					if err != nil || n == 0 {
						t.Fatal("read observation failed", n, err)
					}
					for offset := 0; offset < n; {
						wd := int(int32(binary.NativeEndian.Uint32(buffer[offset:])))
						mask := binary.NativeEndian.Uint32(buffer[offset+4:])
						length := binary.NativeEndian.Uint32(buffer[offset+12:])
						if mask&syscall.IN_Q_OVERFLOW != 0 {
							t.Fatal("file observation overflowed")
						}
						if mask&syscall.IN_OPEN != 0 {
							opens[wd]++
						}
						offset += syscall.SizeofInotifyEvent + int(length)
					}
				}
				// Fresh restoration consumes the same owned bytes from complete
				// Source/Record verification: two independent payload hashes, independent of F.
				if opens[source] != 2 || opens[record] != 2 {
					t.Fatal("shared bytes reread per member or trusted across Loads", count, load, opens[source], opens[record])
				}
				for _, witness := range witnesses {
					if opens[witness] != 1 {
						t.Fatal("physical occurrence witness not independently checked", count, load, witness, opens[witness])
					}
				}
				t.Logf("Load %d: %d children, 1 MiB shared source opened %d times; all %d independent witnesses opened once", load+1, count, opens[source], len(witnesses))
			}
		})
	}
}
