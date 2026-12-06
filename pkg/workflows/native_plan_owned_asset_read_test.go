package workflows

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// Frozen pre-handoff reader. It independently obtains the verified path and
// reopens each payload, so comparison includes original order and source modes.
func oldOwnedAssetRead(s *SQLiteStore, bundle *AssetBundle) ([]AssetInput, error) {
	name, err := s.AssetBundlePath(bundle)
	if err != nil {
		return nil, nativePlanInvalid()
	}
	before, err := os.Lstat(name)
	if err != nil {
		return nil, nativePlanInvalid()
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, nativePlanInvalid()
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(before, opened) {
		return nil, nativePlanInvalid()
	}
	inputs := make([]AssetInput, 0, len(bundle.Entries))
	for _, entry := range bundle.Entries {
		input := AssetInput{Path: entry.Path, Mode: fs.FileMode(entry.Mode)}
		if entry.Kind == "directory" {
			input.Mode |= fs.ModeDir
		} else {
			if noSymlinkComponents(root, entry.Path) != nil {
				return nil, nativePlanInvalid()
			}
			input.Data, err = readRegularAsset(root, entry.Path, entry.Size+1)
			if err != nil || int64(len(input.Data)) != entry.Size || digestBytes(input.Data) != entry.SHA256 {
				return nil, nativePlanInvalid()
			}
		}
		inputs = append(inputs, input)
	}
	return inputs, nil
}

func ownedAssetReadFixture(t *testing.T) (*SQLiteStore, *AssetBundle, string) {
	t.Helper()
	s := retainedAssetStore(t)
	b, err := s.CaptureAssetBundle(t.Context(), randomID(), retainedAssetInputs())
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.assetBundleDirectory(b)
	if err != nil {
		t.Fatal(err)
	}
	return s, b, d
}

func TestNativePlanOwnedAssetReadMatchesOriginalAndDetaches(t *testing.T) {
	s, b, _ := ownedAssetReadFixture(t)
	want, err := oldOwnedAssetRead(s, b)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.readNativePlanBundleContext(t.Context(), b)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("changed owned source order/modes/bytes: %v", err)
	}
	var records []NativePlanRecord
	for _, inputs := range [][]AssetInput{want, got} {
		sources := make([]NativePlanSource, len(inputs))
		for i, input := range inputs {
			sources[i] = NativePlanSource{Classification: "nonsecret", Input: input}
		}
		capture, err := CaptureNativePlan(t.Context(), sources)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, capture.Record())
	}
	if !reflect.DeepEqual(records[0], records[1]) {
		t.Fatal("source handoff changed the admitted capture identity or record")
	}
	fallback, err := s.readNativePlanBundleLegacyContext(t.Context(), b)
	if err != nil || !reflect.DeepEqual(fallback, want) {
		t.Fatal("unsupported-metadata path changed original source bytes", err)
	}
	for i := range got {
		if len(got[i].Data) > 0 {
			got[i].Data[0] ^= 0xff
		}
		got[i].Path = "caller-mutation"
		got[i].Mode = 0777
	}
	again, err := s.readNativePlanBundleContext(t.Context(), b)
	if err != nil || !reflect.DeepEqual(again, want) {
		t.Fatal("caller mutated a later independent read", err)
	}
	// Collection is all-or-nothing even when a private caller reuses its holder.
	read := ownedAssetBundleRead{inputs: got}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d, _ := s.assetBundleDirectory(b)
	if err := verifyAssetBundleDirectoryRead(ctx, d, b, &read); !errors.Is(err, context.Canceled) || read.inputs != nil {
		t.Fatal("canceled read exposed old bytes", err)
	}
}

type ownedAssetReadUnknownInfo struct{ os.FileInfo }

func (ownedAssetReadUnknownInfo) Sys() any { return nil }

func TestNativePlanOwnedAssetReadUnknownStabilityNeverApproves(t *testing.T) {
	_, _, directory := ownedAssetReadFixture(t)
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatal(err)
	}
	unknown := ownedAssetReadUnknownInfo{info}
	if _, _, ok := assetObservationChangeTime(unknown); ok {
		t.Fatal("unknown metadata approved owned byte reuse")
	}
	if sameAssetObservation(unknown, unknown) || sameAssetObservation(nil, info) || sameAssetObservation(info, nil) {
		t.Fatal("unknown or absent metadata approved a stable observation")
	}
}

func TestNativePlanOwnedAssetReadRejectsFreshInjuries(t *testing.T) {
	for _, kind := range []string{"bytes", "truncate", "file-mode", "directory-mode", "missing", "extra-file", "extra-directory", "symlink-file", "symlink-directory", "owner", "manifest", "foreign-origin", "source-mode"} {
		t.Run(kind, func(t *testing.T) {
			s, b, d := ownedAssetReadFixture(t)
			if _, err := s.readNativePlanBundleContext(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(d, "files")
			file := filepath.Join(root, "nested/script.sh")
			mutate := func(name string, data []byte) {
				t.Helper()
				if err := os.Chmod(name, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(name, data, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(name, 0555); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch kind {
			case "bytes":
				mutate(file, bytes.Repeat([]byte("x"), len(retainedAssetInputs()[0].Data)))
			case "truncate":
				mutate(file, []byte("short"))
			case "file-mode":
				err = os.Chmod(file, 0755)
			case "directory-mode":
				err = os.Chmod(filepath.Join(root, "empty"), 0755)
			case "missing":
				err = os.Chmod(filepath.Dir(file), 0755)
				if err == nil {
					err = os.Remove(file)
				}
				if err == nil {
					err = os.Chmod(filepath.Dir(file), 0555)
				}
			case "extra-file":
				err = os.Chmod(root, 0755)
				if err == nil {
					err = os.WriteFile(filepath.Join(root, "extra"), []byte("extra"), 0444)
				}
				if err == nil {
					err = os.Chmod(root, 0555)
				}
			case "extra-directory":
				err = os.Chmod(root, 0755)
				if err == nil {
					err = os.Mkdir(filepath.Join(root, "extra"), 0555)
				}
				if err == nil {
					err = os.Chmod(root, 0555)
				}
			case "symlink-file":
				err = os.Chmod(filepath.Dir(file), 0755)
				if err == nil {
					err = os.Remove(file)
				}
				if err == nil {
					err = os.Symlink(filepath.Join(root, "files"), file)
				}
				if err == nil {
					err = os.Chmod(filepath.Dir(file), 0555)
				}
			case "symlink-directory":
				err = os.Chmod(root, 0755)
				if err == nil {
					err = os.Remove(filepath.Join(root, "empty"))
				}
				if err == nil {
					err = os.Symlink(t.TempDir(), filepath.Join(root, "empty"))
				}
				if err == nil {
					err = os.Chmod(root, 0555)
				}
			case "owner":
				mutate(filepath.Join(d, "owner.json"), []byte(`{}`))
			case "manifest":
				mutate(filepath.Join(d, "bundle.json"), []byte(`{}`))
			case "foreign-origin":
				copy := *b
				copy.OriginID = randomID()
				b = &copy
			case "source-mode":
				copy := *b
				copy.Entries = append([]AssetEntry(nil), b.Entries...)
				copy.Entries[0].Mode ^= 1
				b = &copy
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.readNativePlanBundleContext(t.Context(), b)
			if err == nil || err.Error() != "invalid_retained_native_plan" || got != nil {
				t.Fatal("fresh corrupt source accepted or exposed diagnostics", got, err)
			}
		})
	}
}

// The scheduling seam is a test-only Context implementation. Production has no
// callback or mutable counter. Its third Err observation follows the first
// regular payload read; all final checks still inspect actual filesystem data.
type ownedAssetReadContext struct {
	context.Context
	calls   int
	at      int
	observe func() error
}

func (c *ownedAssetReadContext) Err() error {
	c.calls++
	if c.calls == c.at {
		return c.observe()
	}
	return c.Context.Err()
}

func TestNativePlanOwnedAssetReadCancellationAtReadBoundary(t *testing.T) {
	for _, at := range []int{1, 2, 3, 4, 5, 6} {
		s, b, _ := ownedAssetReadFixture(t)
		ctx := &ownedAssetReadContext{Context: t.Context(), at: at, observe: func() error { return context.Canceled }}
		got, err := s.readNativePlanBundleContext(ctx, b)
		if !errors.Is(err, context.Canceled) || got != nil {
			t.Fatal("interrupted verification became integrity drift or escaped bytes", at, got, err)
		}
	}
}

func TestNativePlanOwnedAssetReadParallelWriterRefused(t *testing.T) {
	for _, kind := range []string{"same-size-write", "same-size-write-restored-mtime", "replace-file", "chmod-after-read", "owner-after-read", "replace-files-root"} {
		t.Run(kind, func(t *testing.T) {
			s, b, d := ownedAssetReadFixture(t)
			// Lexical first payload is data/raw.bin. A real second goroutine
			// changes it only after the reader captured its original bytes.
			file := filepath.Join(d, "files/data/raw.bin")
			paused, release := make(chan struct{}), make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			guard := &ownedAssetReadContext{Context: ctx, at: 3, observe: func() error {
				close(paused)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			type outcome struct {
				inputs []AssetInput
				err    error
			}
			done := make(chan outcome, 1)
			go func() { v, err := s.readNativePlanBundleContext(guard, b); done <- outcome{v, err} }()
			select {
			case <-paused:
			case <-ctx.Done():
				t.Fatal("reader did not reach actual postread boundary")
			}
			var wg sync.WaitGroup
			wg.Add(1)
			var writerErr error
			go func() {
				defer wg.Done()
				switch kind {
				case "same-size-write", "same-size-write-restored-mtime":
					before, err := os.Stat(file)
					if err != nil {
						writerErr = err
						return
					}
					writerErr = os.Chmod(file, 0644)
					if writerErr == nil {
						writerErr = os.WriteFile(file, []byte{7, 8, 9}, 0644)
					}
					if writerErr == nil {
						writerErr = os.Chmod(file, 0444)
					}
					if writerErr == nil && kind == "same-size-write-restored-mtime" {
						writerErr = os.Chtimes(file, before.ModTime(), before.ModTime())
					}
				case "replace-file":
					writerErr = os.Chmod(filepath.Dir(file), 0755)
					if writerErr == nil {
						writerErr = os.Remove(file)
					}
					if writerErr == nil {
						writerErr = os.WriteFile(file, []byte{0, 255, 10}, 0444)
					}
					if writerErr == nil {
						writerErr = os.Chmod(filepath.Dir(file), 0555)
					}
				case "chmod-after-read":
					writerErr = os.Chmod(file, 0644)
				case "owner-after-read":
					name := filepath.Join(d, "owner.json")
					writerErr = os.Chmod(name, 0644)
					if writerErr == nil {
						writerErr = os.WriteFile(name, []byte(`{}`), 0644)
					}
				case "replace-files-root":
					writerErr = os.Chmod(d, 0755)
					if writerErr == nil {
						writerErr = os.Rename(filepath.Join(d, "files"), filepath.Join(d, "previous-files"))
					}
					if writerErr == nil {
						writerErr = os.Mkdir(filepath.Join(d, "files"), 0555)
					}
				}
			}()
			wg.Wait()
			close(release)
			var got outcome
			select {
			case got = <-done:
			case <-ctx.Done():
				t.Fatal("reader did not join after writer")
			}
			if writerErr != nil {
				t.Fatal(writerErr)
			}
			if got.err == nil || got.err.Error() != "invalid_retained_native_plan" || got.inputs != nil {
				t.Fatal("parallel writer escaped owned byte checks", got.err)
			}
		})
	}
}

// This uses the same real post-first-read seam as the parallel-writer controls.
// The independent hash must refuse the changed bytes before metadata guards;
// restored mtime is not evidence that the original content is still present.
func TestNativePlanOwnedAssetReadIndependentDigestPrecedesMetadataGuards(t *testing.T) {
	_, bundle, directory := ownedAssetReadFixture(t)
	name := filepath.Join(directory, "files/data/raw.bin")
	before, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &ownedAssetReadContext{Context: t.Context(), at: 3, observe: func() error {
		if err := os.Chmod(name, 0644); err != nil {
			return err
		}
		if err := os.WriteFile(name, []byte{7, 8, 9}, 0644); err != nil {
			return err
		}
		if err := os.Chmod(name, 0444); err != nil {
			return err
		}
		return os.Chtimes(name, before.ModTime(), before.ModTime())
	}}
	var read ownedAssetBundleRead
	err = verifyAssetBundleDirectoryRead(ctx, directory, bundle, &read)
	if err == nil || !strings.Contains(err.Error(), "independent checksum mismatch: data/raw.bin") || read.inputs != nil {
		t.Fatal("second content hash did not reject before final metadata checks", read.inputs, err)
	}
}
