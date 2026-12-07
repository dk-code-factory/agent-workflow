package runtimeexec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strconv"

	"github.com/dk-code-factory/agent-workflow/pkg/containerapi"
)

// CapturedSourceOwnerMapping describes only the one supported read-only source
// ownership projection. A value of this type never grants launch authority.
type CapturedSourceOwnerMapping struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	UID     int    `json:"uid"`
	GID     int    `json:"gid"`
}

type capturedSourceMappingCandidate struct {
	source            *CapturedSource
	policy, selection []byte
	mapping           CapturedSourceOwnerMapping
}

// Failure leaves old launch behavior unchanged and makes the new v2 read
// unavailable. Only the genuine LaunchContainer request can mint a candidate.
func prepareCapturedSourceMapping(ctx context.Context, o LaunchOptions, q containerapi.CreateRequest) *capturedSourceMappingCandidate {
	uid, gid := os.Getuid(), os.Getgid()
	if runtime.GOOS != "linux" || uid <= 0 || gid <= 0 || uint64(uid) >= 1<<32-1 || uint64(gid) >= 1<<32-1 || os.Geteuid() != uid || os.Getegid() != gid || o.CapturedSource == nil || o.Policy.UID == nil || o.Policy.GID == nil || *o.Policy.UID != uid || *o.Policy.GID != gid || o.Selection.Transport != containerapi.PodmanCLI || o.Selection.Endpoint != "" || !q.KeepID || q.User != strconv.Itoa(uid)+":"+strconv.Itoa(gid) {
		return nil
	}
	if err := o.CapturedSource.checkMappingOwners(ctx, uid, gid); err != nil {
		return nil
	}
	policy, err := json.Marshal(o.Policy)
	if err != nil {
		return nil
	}
	selection, err := json.Marshal(o.Selection)
	if err != nil {
		return nil
	}
	return &capturedSourceMappingCandidate{source: o.CapturedSource, policy: policy, selection: selection, mapping: CapturedSourceOwnerMapping{1, "local-podman-keepid-engine-owner-v1", uid, gid}}
}

// checkMappingOwners proves only current held/named numeric owners, not source
// contents or kernel read-only flags. Workflows and the guardian prove those.
func (s *CapturedSource) checkMappingOwners(ctx context.Context, uid, gid int) error {
	if s == nil || ctx == nil {
		return fmt.Errorf("captured source owner mapping requires current context")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(ctx); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.path)
	if err != nil {
		return err
	}
	defer root.Close()
	openedRoot, err := root.Stat(".")
	if err != nil || !os.SameFile(openedRoot, s.dirs[0].info) {
		return fmt.Errorf("captured source owner root changed")
	}
	count := 0
	var size int64
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if path != "." {
			count++
		}
		if count > 4096 {
			return fmt.Errorf("captured source owner tree exceeds entry bound")
		}
		before, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if before.Mode()&os.ModeSymlink != 0 || (!before.IsDir() && !before.Mode().IsRegular()) {
			return fmt.Errorf("captured source owner tree contains unsupported entry")
		}
		f, err := root.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		held, err := f.Stat()
		if err != nil {
			return err
		}
		named, err := root.Lstat(path)
		if err != nil || !os.SameFile(before, held) || !os.SameFile(held, named) || before.Mode() != held.Mode() || held.Mode() != named.Mode() {
			return fmt.Errorf("captured source owner tree changed")
		}
		for _, info := range []os.FileInfo{before, held, named} {
			u, g, e := capturedSourceOwner(info)
			if e != nil || u != uint32(uid) || g != uint32(gid) {
				return fmt.Errorf("captured source owner tree is foreign")
			}
		}
		if held.Mode().IsRegular() {
			size += held.Size()
			if held.Size() < 0 || size > 64<<20 {
				return fmt.Errorf("captured source owner tree exceeds byte bound")
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	finalRoot, err := root.Stat(".")
	if err != nil || !os.SameFile(openedRoot, finalRoot) {
		return fmt.Errorf("captured source owner root changed")
	}
	if err = s.checkLocked(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

// enterMappingExec is a short, irreversible history transition. It never holds
// the mutex across runtime, journal or filesystem calls or serializes workloads.
func (s *ContainerSession) enterMappingExec(user string) error {
	s.sourceMappingMu.Lock()
	defer s.sourceMappingMu.Unlock()
	if user != "" {
		if s.sourceMappingActive {
			return fmt.Errorf("source owner mapping forbids resident user override")
		}
		s.sourceMappingOverride = true
	}
	return nil
}

// ReadCapturedSourceOwnerMapping is trusted in-process v2 projection only. The
// workflow must authenticate its actual capability/source/policy before calling.
// Old v1 reads do not call it and never activate this one-way restriction.
func (s *ContainerSession) ReadCapturedSourceOwnerMapping(ctx context.Context, expected *CapturedSource, policy Policy, selection containerapi.Selection) (CapturedSourceOwnerMapping, error) {
	var none CapturedSourceOwnerMapping
	if s == nil || ctx == nil {
		return none, fmt.Errorf("source mapping session/context unavailable")
	}
	s.sourceMappingMu.Lock()
	candidate := s.sourceMapping
	invalid := candidate == nil || s.sourceClosed.Load() || s.sourceMappingOverride
	s.sourceMappingMu.Unlock()
	if !invalid && (os.Getuid() != candidate.mapping.UID || os.Geteuid() != candidate.mapping.UID || os.Getgid() != candidate.mapping.GID || os.Getegid() != candidate.mapping.GID) {
		return none, fmt.Errorf("source mapping engine owner changed")
	}
	if invalid || candidate.source != expected {
		return none, fmt.Errorf("source owner mapping unavailable or overridden")
	}
	p, err := json.Marshal(policy)
	if err != nil {
		return none, err
	}
	sel, err := json.Marshal(selection)
	if err != nil {
		return none, err
	}
	if !bytes.Equal(p, candidate.policy) || !bytes.Equal(sel, candidate.selection) || s.Owner.Selection == nil {
		return none, fmt.Errorf("source owner mapping policy/selection changed")
	}
	actual, err := json.Marshal(*s.Owner.Selection)
	if err != nil || !bytes.Equal(actual, candidate.selection) {
		return none, fmt.Errorf("source owner mapping session selection changed")
	}
	if err = s.CheckCapturedSource(ctx, expected); err != nil {
		return none, err
	}
	if err = expected.checkMappingOwners(ctx, candidate.mapping.UID, candidate.mapping.GID); err != nil {
		return none, err
	}
	if err = ctx.Err(); err != nil {
		return none, err
	}
	s.sourceMappingMu.Lock()
	defer s.sourceMappingMu.Unlock()
	if s.sourceMapping != candidate || s.sourceMappingOverride || s.sourceClosed.Load() {
		return none, fmt.Errorf("source owner mapping changed during observation")
	}
	if err = ctx.Err(); err != nil {
		return none, err
	}
	if expected.ctx == nil {
		return none, fmt.Errorf("source mapping owning context unavailable")
	}
	if err = expected.ctx.Err(); err != nil {
		return none, err
	}
	s.sourceMappingActive = true
	return candidate.mapping, nil
}
