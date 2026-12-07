//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package workflows

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Frozen second-pass oracle from the original verifyAssetBundleDirectoryRead:
// independently reopen, bound the actual read to Size+1, retain then hash bytes.
func originalIndependentAssetDigest(root *os.Root, name string, limit int64) (int64, string, error) {
	contents, err := readRegularAsset(root, name, limit)
	return int64(len(contents)), digestBytes(contents), err
}

func TestNativePlanOwnedAssetReadIndependentDigestMatchesOriginal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	scratch := make([]byte, 32<<10)
	for _, size := range []int{0, 1, (32 << 10) - 1, 32 << 10, (32 << 10) + 1, (3 << 15) + 17, 154508} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			if err := ctx.Err(); err != nil {
				t.Fatal(err)
			}
			data := bytes.Repeat([]byte{0, 7, 255, 13, 10}, (size+4)/5)[:size]
			name := fmt.Sprintf("payload-%d", size)
			if err := os.WriteFile(filepath.Join(directory, name), data, 0600); err != nil {
				t.Fatal(err)
			}
			for _, limit := range []int64{int64(size), int64(size) + 1} {
				wantCount, wantDigest, wantErr := originalIndependentAssetDigest(root, name, limit)
				count, digest, err := independentAssetDigest(root, name, limit, scratch)
				if wantErr != nil || err != nil || count != wantCount || digest != wantDigest || count != int64(size) || digest != digestBytes(data) {
					t.Fatalf("independent observation changed at limit%d: old%d/%s/%v new%d/%s/%v", limit, wantCount, wantDigest, wantErr, count, digest, err)
				}
			}
			// A larger physical file is read only through the original Size+1
			// bound. The caller still has to refuse its count/digest mismatch.
			if size > 0 {
				count, digest, err := independentAssetDigest(root, name, int64(size)-1, scratch)
				if err != nil || count != int64(size)-1 || digest != digestBytes(data[:size-1]) {
					t.Fatal("stream ignored the exact read bound", count, digest, err)
				}
			}
		})
	}
	if len(scratch) != 32<<10 || cap(scratch) != 32<<10 {
		t.Fatal("call-owned scratch grew with payload size")
	}
}

func TestNativePlanOwnedAssetReadIndependentDigestOpenAndTypeErrorsMatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	directory := t.TempDir()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Mkdir(filepath.Join(directory, "directory"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "payload"), []byte("captured"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("payload", filepath.Join(directory, "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"absent", "directory"} {
		t.Run(name, func(t *testing.T) {
			if err := ctx.Err(); err != nil {
				t.Fatal(err)
			}
			_, _, oldErr := originalIndependentAssetDigest(root, name, 9)
			_, _, err := independentAssetDigest(root, name, 9, make([]byte, 32<<10))
			if oldErr == nil || err == nil || reflect.TypeOf(err) != reflect.TypeOf(oldErr) || err.Error() != oldErr.Error() {
				t.Fatal("independent open/type refusal changed", oldErr, err)
			}
		})
	}
	// os.Root resolves an in-root symlink before the descriptor open. The
	// raw helper must keep that original behavior; the verifier's unchanged
	// noSymlinkComponents gate is what refuses this alias before either read.
	wantCount, wantDigest, oldErr := originalIndependentAssetDigest(root, "link", 9)
	count, digest, err := independentAssetDigest(root, "link", 9, make([]byte, 32<<10))
	if oldErr != nil || err != nil || count != wantCount || digest != wantDigest || count != 8 || noSymlinkComponents(root, "link") == nil {
		t.Fatal("raw helper compatibility or independent caller path gate changed", oldErr, err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	_, _, oldErr = originalIndependentAssetDigest(root, "payload", 9)
	_, _, err = independentAssetDigest(root, "payload", 9, make([]byte, 32<<10))
	if oldErr == nil || err == nil || err.Error() != oldErr.Error() {
		t.Fatal("closed owned root refusal changed", oldErr, err)
	}
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestNativePlanOwnedAssetReadIndependentDigestMultiChunkWriterRefused(t *testing.T) {
	for _, injury := range []string{"same-size-restored-mtime", "truncate", "grow-one-byte"} {
		t.Run(injury, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			store := retainedAssetStore(t)
			data := bytes.Repeat([]byte{0, 7, 255, 13, 10}, 20001)
			inputs := []AssetInput{{Path: "multi-chunk", Mode: 0640, Data: data}}
			bundle, err := store.CaptureAssetBundle(ctx, randomID(), inputs)
			if err != nil {
				t.Fatal(err)
			}
			directory, err := store.assetBundleDirectory(bundle)
			if err != nil {
				t.Fatal(err)
			}
			got, err := store.readNativePlanBundleContext(ctx, bundle)
			if err != nil || !reflect.DeepEqual(got, inputs) {
				t.Fatal("fresh multi-chunk owned output changed", err)
			}
			name := filepath.Join(directory, "files/multi-chunk")
			before, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			paused, release := make(chan struct{}), make(chan struct{})
			writer := make(chan error, 1)
			go func() {
				select {
				case <-paused:
				case <-ctx.Done():
					writer <- ctx.Err()
					return
				}
				changed := bytes.Clone(data)
				switch injury {
				case "same-size-restored-mtime":
					changed[len(changed)-1] ^= 0xff
				case "truncate":
					changed = changed[:len(changed)-1]
				case "grow-one-byte":
					changed = append(changed, 1)
				}
				writeErr := os.Chmod(name, 0644)
				if writeErr == nil {
					writeErr = os.WriteFile(name, changed, 0644)
				}
				if writeErr == nil {
					writeErr = os.Chmod(name, 0444)
				}
				if writeErr == nil {
					writeErr = os.Chtimes(name, before.ModTime(), before.ModTime())
				}
				writer <- writeErr
				close(release)
			}()
			// With this one-file admitted bundle, the third Err call is the
			// actual post-first-read boundary, before walk/second open/hash.
			guard := &ownedAssetReadContext{Context: ctx, at: 3, observe: func() error {
				close(paused)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			var read ownedAssetBundleRead
			err = verifyAssetBundleDirectoryRead(guard, directory, bundle, &read)
			select {
			case writeErr := <-writer:
				if writeErr != nil {
					t.Fatal(writeErr)
				}
			case <-ctx.Done():
				t.Fatal("actual writer did not join", ctx.Err())
			}
			if err == nil || !strings.Contains(err.Error(), "independent checksum mismatch: multi-chunk") || read.inputs != nil {
				t.Fatal("multi-chunk second observation did not refuse before metadata or published partial bytes", err)
			}
		})
	}
}
