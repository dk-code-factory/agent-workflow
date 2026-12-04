package operational

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestFilesystemThresholdsAreIndependent(t *testing.T) {
	path := t.TempDir()
	_, err := StatFilesystem(path)
	if err != nil {
		t.Fatal(err)
	}
	tooManyBytes := ^uint64(0)
	zero := uint64(0)
	if _, err = (Config{MinFreeBytes: &tooManyBytes, MinFreeInodes: &zero}).Check(path); err == nil {
		t.Fatal("byte exhaustion not detected")
	}
	tooManyInodes := ^uint64(0)
	if _, err = (Config{MinFreeBytes: &zero, MinFreeInodes: &tooManyInodes}).Check(path); err == nil {
		t.Fatal("inode exhaustion not detected")
	}
	// Impossible thresholds are stable even when other processes free resources.
	// Never fill the developer's filesystem.
	if _, err = (Config{MinFreeBytes: &zero, MinFreeInodes: &zero}).Check(path); err != nil {
		t.Fatal(err)
	}
}

func TestControllerLogsRotateAndRetainThreeFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.log")
	log := &RotatingLog{Path: path, MaxBytes: 32, Backups: 3}
	for i := 0; i < 8; i++ {
		if _, err := log.Write(bytes.Repeat([]byte{byte('a' + i)}, 24)); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, path + ".1", path + ".2", path + ".3"} {
		info, err := os.Stat(name)
		if err != nil || info.Size() != 24 || info.Mode().Perm() != 0600 {
			t.Fatal(name, info, err)
		}
	}
	if _, err := os.Stat(path + ".4"); !os.IsNotExist(err) {
		t.Fatal("unbounded controller log history")
	}
}

func TestRotationCloseFailureDoesNotPoisonLaterWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.log")
	log := &RotatingLog{Path: path, MaxBytes: 8, Backups: 1}
	defer log.Close()
	if _, err := log.Write([]byte("retained")); err != nil {
		t.Fatal(err)
	}
	// Simulate a close failure whose file handle is already unusable, as with
	// a delayed filesystem close error, without failing a shared filesystem.
	if err := log.file.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := log.Write([]byte("retry")); n != 0 || err == nil {
		t.Fatal("rotation close failure disappeared", n, err)
	}
	if log.file != nil {
		t.Fatal("failed rotation retained a closed descriptor")
	}
	if n, err := log.Write([]byte("retry")); n != 5 || err != nil {
		t.Fatal("logging did not recover after close failure", n, err)
	}
	current, err := os.ReadFile(path)
	if err != nil || string(current) != "retry" {
		t.Fatal(string(current), err)
	}
	previous, err := os.ReadFile(path + ".1")
	if err != nil || string(previous) != "retained" {
		t.Fatal("rotation lost retained records", string(previous), err)
	}
}
