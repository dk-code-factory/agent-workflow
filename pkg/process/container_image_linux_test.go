//go:build linux

package process

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedContainerImageRejectsChangedAndAliasedImages(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "image")
	raw := []byte("owned executable fixture")
	if err := os.WriteFile(path, raw, 0700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	expected := hex.EncodeToString(sum[:])
	file, err := openContainerImage(path, expected, int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := os.Rename(path, path+"-original"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0700); err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	original, statErr := os.Stat(path + "-original")
	if err != nil || statErr != nil || !os.SameFile(info, original) {
		t.Fatal("held image changed after pathname replacement", err, statErr)
	}
	if f, err := openContainerImage(path, expected, int64(len(raw))); err == nil {
		f.Close()
		t.Fatal("replacement accepted")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(path+"-original", link); err != nil {
		t.Fatal(err)
	}
	if f, err := openContainerImage(link, expected, int64(len(raw))); err == nil {
		f.Close()
		t.Fatal("symlink image accepted")
	}
	if err := os.Symlink(root, filepath.Join(root, "parent")); err != nil {
		t.Fatal(err)
	}
	if f, err := openContainerImage(filepath.Join(root, "parent", "image-original"), expected, int64(len(raw))); err == nil {
		f.Close()
		t.Fatal("symlink parent accepted")
	}
	if f, err := openContainerImage(path+"-original", strings.Repeat("0", 64), int64(len(raw))); err == nil {
		f.Close()
		t.Fatal("wrong digest accepted")
	}
	if f, err := openContainerImage(path+"-original", expected, int64(len(raw))+1); err == nil {
		f.Close()
		t.Fatal("wrong size accepted")
	}
}

func TestManagedContainerCommandCannotChooseAnotherImagePath(t *testing.T) {
	for _, argv := range [][]string{
		{"__managed_image_v1"},
		{"__managed_image_v1", strings.Repeat("a", 64), "10", "/workspace/replacement", "--config"},
		{"__managed_image_v1", strings.Repeat("a", 64), "1073741825", ManagedContainerImage, "--config"},
		{"__managed_image_v1", strings.Repeat("A", 64), "10", ManagedContainerImage, "--config"},
	} {
		if cmd, closeImage, _, err := containerWorkloadCommand(context.Background(), argv); err == nil {
			closeImage()
			t.Fatalf("unadmitted image command accepted: %+v", cmd.Args)
		}
	}
}
