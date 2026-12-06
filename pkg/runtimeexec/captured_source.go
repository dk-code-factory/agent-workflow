package runtimeexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// CapturedSource holds one engine-prepared files-root. It proves only its local
// identity and execution binding, never native-plan admission or source bytes.
// The owning workflow must independently verify its captured source and retain
// this handle until all linked sessions and capability readers have joined.
type CapturedSource struct {
	mu      sync.Mutex
	ctx     context.Context
	binding Binding
	path    string
	dirs    []capturedSourceDirectory
	closed  bool
}

type capturedSourceDirectory struct {
	path     string
	file     *os.File
	info     os.FileInfo
	uid, gid uint32
}

// OpenCapturedSource seals a fixed launch-only root, not a caller-selected mount
// or a source authority grant. Only trusted in-process workflow preparation may
// use it, after its complete native/source/admission proof. Preparation consumes
// operationCtx; the handle never outlives owningScopeCtx. Close is caller-owned.
func OpenCapturedSource(operationCtx, owningScopeCtx context.Context, filesRoot string) (*CapturedSource, error) {
	if operationCtx == nil || owningScopeCtx == nil {
		return nil, fmt.Errorf("captured source requires operation and owning scope contexts")
	}
	checkContexts := func() error {
		if err := owningScopeCtx.Err(); err != nil {
			return err
		}
		return operationCtx.Err()
	}
	if err := checkContexts(); err != nil {
		return nil, err
	}
	b, ok := BindingFrom(owningScopeCtx)
	operation, operationOK := BindingFrom(operationCtx)
	if !ok || !operationOK || b.RunID == "" || b.Generation <= 0 || b.Owner == "" ||
		operation.RunID != b.RunID || operation.Generation != b.Generation || operation.Owner != b.Owner {
		return nil, fmt.Errorf("captured source requires execution ownership")
	}
	if !filepath.IsAbs(filesRoot) || filepath.Clean(filesRoot) != filesRoot {
		return nil, fmt.Errorf("captured source requires a canonical files-root")
	}
	s := &CapturedSource{ctx: owningScopeCtx, binding: b, path: filesRoot}
	failed := true
	defer func() {
		if failed {
			_ = s.Close()
		}
	}()
	for path := filesRoot; ; path = filepath.Dir(path) {
		if err := checkContexts(); err != nil {
			return nil, err
		}
		before, err := os.Lstat(path)
		if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("captured source requires real directories")
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		opened, err := f.Stat()
		if err != nil || !os.SameFile(before, opened) || before.Mode() != opened.Mode() {
			_ = f.Close()
			return nil, fmt.Errorf("captured source directory changed while opening")
		}
		uid, gid, err := capturedSourceOwner(opened)
		if err != nil || (path == filesRoot && uid != uint32(os.Getuid())) {
			_ = f.Close()
			return nil, fmt.Errorf("captured source directory owner unavailable or foreign")
		}
		s.dirs = append(s.dirs, capturedSourceDirectory{path: path, file: f, info: opened, uid: uid, gid: gid})
		if path == filepath.Dir(path) {
			break
		}
	}
	if err := s.checkLocked(operationCtx); err != nil {
		return nil, err
	}
	if err := checkContexts(); err != nil {
		return nil, err
	}
	failed = false
	return s, nil
}

func (s *CapturedSource) checkLocked(operationCtx context.Context) error {
	if s.closed || s.ctx == nil || len(s.dirs) == 0 || s.path == "" {
		return fmt.Errorf("captured source handle is unavailable")
	}
	checkContexts := func() error {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if operationCtx != nil {
			return operationCtx.Err()
		}
		return nil
	}
	if err := checkContexts(); err != nil {
		return err
	}
	for i, dir := range s.dirs {
		if err := checkContexts(); err != nil {
			return err
		}
		opened, err := dir.file.Stat()
		if err != nil {
			return err
		}
		named, err := os.Lstat(dir.path)
		if err != nil || !named.IsDir() || !os.SameFile(opened, dir.info) ||
			!os.SameFile(named, opened) || named.Mode() != dir.info.Mode() || opened.Mode() != dir.info.Mode() {
			return fmt.Errorf("captured source directory association changed")
		}
		uid, gid, err := capturedSourceOwner(opened)
		if err != nil || uid != dir.uid || gid != dir.gid {
			return fmt.Errorf("captured source directory owner changed")
		}
		uid, gid, err = capturedSourceOwner(named)
		if err != nil || uid != dir.uid || gid != dir.gid {
			return fmt.Errorf("captured source named directory owner changed")
		}
		if i == 0 && opened.Mode().Perm() != 0555 {
			return fmt.Errorf("captured source files-root must be immutable directory0555")
		}
	}
	return checkContexts()
}

func (s *CapturedSource) pathFor(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(ctx); err != nil {
		return "", err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		b, ok := BindingFrom(ctx)
		if !ok || b.RunID != s.binding.RunID || b.Generation != s.binding.Generation || b.Owner != s.binding.Owner {
			return "", fmt.Errorf("captured source execution binding changed")
		}
	}
	if err := s.ctx.Err(); err != nil {
		return "", err
	}
	return s.path, nil
}

// Check rechecks the held/named root and the supplied current execution binding.
// It does not verify native source contents or replace a workflow's fresh proof.
func (s *CapturedSource) Check(ctx context.Context) error {
	if s == nil || ctx == nil {
		return fmt.Errorf("captured source handle and current context required")
	}
	_, err := s.pathFor(ctx)
	return err
}

func (s *CapturedSource) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var first error
	for _, dir := range s.dirs {
		if err := dir.file.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
