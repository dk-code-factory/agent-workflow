package plugins

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ReserveDispatchSessionStart persists a one-shot transport/admission decision
// before an uncertain call. A retained reservation never permits another start;
// only the existing admission journal can reconcile it to its original run.
// There is deliberately no automatic removal or retry operation.
func ReserveDispatchSessionStart(stateDir, phase string, i DispatchSessionIntent) error {
	if phase != "transport" && phase != "admission" {
		return fmt.Errorf("invalid dispatcher receipt phase")
	}
	if err := i.Validate(true); err != nil {
		return err
	}
	// Paths are installation details: immutable bytes and workspace are binding.
	copy := i
	copy.Intent.Scope.OriginalRoot = ""
	copy.Intent.DerivedRoot = ""
	raw, err := json.Marshal(copy)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	record := []byte(hex.EncodeToString(sum[:]) + "\n")
	dir := filepath.Join(stateDir, "dispatcher-starts", phase)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, name := range []string{stateDir, filepath.Dir(dir), dir} {
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("dispatcher start receipts require private real directories")
		}
	}
	// Make newly created directory links durable before reserving the send.
	for _, name := range []string{stateDir, filepath.Dir(dir), dir} {
		directory, err := os.Open(name)
		if err != nil {
			return err
		}
		syncErr := directory.Sync()
		closeErr := directory.Close()
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	name := i.Provenance().AdmissionRequestID() + ".receipt"
	if i.Purpose == "workflow" {
		key := sha256.Sum256([]byte(i.Intent.Scope.RequestID))
		name = "dispatch-workflow-" + hex.EncodeToString(key[:]) + ".receipt"
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if os.IsExist(err) {
		old, openErr := openSourceFile(root, name)
		if openErr != nil {
			return openErr
		}
		defer old.Close()
		info, statErr := old.Stat()
		if statErr != nil {
			return statErr
		}
		if !info.Mode().IsRegular() || info.Size() > 128 {
			return fmt.Errorf("invalid dispatcher start receipt")
		}
		retained, readErr := io.ReadAll(io.LimitReader(old, 129))
		if readErr != nil {
			return readErr
		}
		if !bytes.Equal(record, retained) {
			return fmt.Errorf("dispatcher correlation reused with different bound content")
		}
		return errDispatchUncertain
	}
	if err != nil {
		return err
	}
	_, writeErr := f.Write(record)
	syncErr := f.Sync()
	closeErr := f.Close()
	// A partial record remains a fail-closed hold; failure never removes it.
	if writeErr != nil {
		return writeErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
