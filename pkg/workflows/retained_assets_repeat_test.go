package workflows

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestAssetBundleRepeatChecksCurrentTreeWithoutStaging(t *testing.T) {
	s := retainedAssetStore(t)
	inputs := retainedAssetInputs()
	b, err := s.CaptureAssetBundle(t.Context(), randomID(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(s.Dir, "assets", "staging")
	stamp := time.Unix(123456, 0)
	if err := os.Chtimes(staging, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(staging)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.CaptureAssetBundle(t.Context(), b.OriginID, inputs)
	if err != nil || !reflect.DeepEqual(b, again) {
		t.Fatalf("repeat identity: %v, %v", again, err)
	}
	after, err := os.Stat(staging)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("repeat modified staging: %v", err)
	}
	// Neither the returned header nor the supplied source is retained as a
	// successful observation that could bless a later independent call.
	again.Entries[0].SHA256 = "mutated"
	fresh, err := s.CaptureAssetBundle(t.Context(), b.OriginID, retainedAssetInputs())
	if err != nil || !reflect.DeepEqual(b, fresh) {
		t.Fatalf("returned manifest aliased future capture: %v", err)
	}
	inputs[0].Data[0] ^= 1
	changed, err := s.CaptureAssetBundle(t.Context(), b.OriginID, inputs)
	if err != nil || changed.ID == b.ID {
		t.Fatalf("changed input reused old identity: %v", err)
	}
	other, err := s.CaptureAssetBundle(t.Context(), randomID(), retainedAssetInputs())
	if err != nil || other.ID != b.ID || other.OriginID == b.OriginID {
		t.Fatalf("different owner reused prior storage: %v", err)
	}
}

func TestAssetBundleRepeatRefusesFreshCorruption(t *testing.T) {
	for _, kind := range []string{"bytes", "mode", "missing", "symlink", "extra", "manifest", "owner"} {
		t.Run(kind, func(t *testing.T) {
			s := retainedAssetStore(t)
			b, err := s.CaptureAssetBundle(t.Context(), randomID(), retainedAssetInputs())
			if err != nil {
				t.Fatal(err)
			}
			directory, err := s.assetBundleDirectory(b)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(directory, "files", "nested", "script.sh")
			switch kind {
			case "bytes":
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(file, 0644); err != nil {
					t.Fatal(err)
				}
				raw := []byte("#!/bin/sh\necho captured\n")
				raw[0] ^= 1
				if err := os.WriteFile(file, raw, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(file, info.Mode()); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			case "mode":
				err = os.Chmod(file, 0444)
			case "missing", "symlink":
				if err = os.Chmod(filepath.Dir(file), 0755); err == nil {
					err = os.Remove(file)
				}
				if err == nil && kind == "symlink" {
					err = os.Symlink(filepath.Join(t.TempDir(), "foreign"), file)
				}
			case "extra":
				root := filepath.Join(directory, "files")
				if err = os.Chmod(root, 0755); err == nil {
					err = os.WriteFile(filepath.Join(root, "undeclared"), []byte("extra"), 0444)
				}
			case "manifest", "owner":
				name := filepath.Join(directory, "bundle.json")
				if kind == "owner" {
					name = filepath.Join(directory, "owner.json")
				}
				if err = os.Chmod(name, 0600); err == nil {
					err = os.WriteFile(name, []byte(`{}`), 0400)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "missing" || kind == "symlink" {
				if err := os.Chmod(filepath.Dir(file), 0555); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "extra" {
				if err := os.Chmod(filepath.Join(directory, "files"), 0555); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := s.CaptureAssetBundle(t.Context(), b.OriginID, retainedAssetInputs()); err == nil || got != nil {
				t.Fatalf("accepted changed %s: %v, %v", kind, got, err)
			}
		})
	}
}

type assetRepeatCancelContext struct {
	context.Context
	calls, cancelAt int
}

func (c *assetRepeatCancelContext) Err() error {
	c.calls++
	if c.calls >= c.cancelAt {
		return context.Canceled
	}
	return nil
}

func TestAssetBundleRepeatCancellationDuringFreshVerification(t *testing.T) {
	s := retainedAssetStore(t)
	inputs := retainedAssetInputs()
	b, err := s.CaptureAssetBundle(t.Context(), randomID(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	// Description checks at entry, source entry, and each source. Cancellation
	// then becomes visible only when the existing physical tree is rechecked.
	for _, checkpoint := range []int{len(inputs) + 3, len(inputs) + 5} {
		ctx := &assetRepeatCancelContext{Context: t.Context(), cancelAt: checkpoint}
		if got, err := s.CaptureAssetBundle(ctx, b.OriginID, inputs); got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("accepted canceled fresh verification: %v, %v (%d)", got, err, ctx.calls)
		}
	}
	if err := s.VerifyAssetBundle(b); err != nil {
		t.Fatalf("cancellation changed existing owned materialization: %v", err)
	}
}
