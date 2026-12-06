package workflows

import (
	"bytes"
	"context"
	"sync"
)

// Cache only scalar helper scope from one fully decoded checkpoint. Every
// lookup still queries the current row and compares all stored bytes and fence
// columns. This preserves Load's format/version checks without repeatedly
// decoding large workflow results for each helper recovery hook.
type checkpointTaskGroupCache struct {
	mu           sync.Mutex
	valid        bool
	run          string
	generation   int64
	owner        string
	record       []byte
	snapshot     []byte
	group        string
	identityOnly bool
}

func (s *SQLiteStore) checkpointTaskGroup(ctx context.Context, run string) (string, error) {
	metadata, err := s.checkpointHelperMetadata(ctx, run)
	return metadata.group, err
}

type helperCheckpointMetadata struct {
	group        string
	identityOnly bool
}

func (s *SQLiteStore) checkpointHelperMetadata(ctx context.Context, run string) (helperCheckpointMetadata, error) {
	statement, err := s.journalStatement(ctx, checkpointTaskGroupStatement)
	if err != nil {
		return helperCheckpointMetadata{}, err
	}
	var record, snapshot []byte
	var generation int64
	var owner string
	if err := statement.QueryRowContext(ctx, run).Scan(&record, &snapshot, &generation, &owner); err != nil {
		return helperCheckpointMetadata{}, err
	}
	if err := s.verifyNativePlan(ctx, run, s.nativePlanVerifier()); err != nil {
		return helperCheckpointMetadata{}, err
	}
	cache := s.taskGroupCache
	cache.mu.Lock()
	if cache.valid && cache.run == run && cache.generation == generation && cache.owner == owner &&
		bytes.Equal(cache.record, record) && bytes.Equal(cache.snapshot, snapshot) {
		metadata := helperCheckpointMetadata{group: cache.group, identityOnly: cache.identityOnly}
		cache.mu.Unlock()
		return metadata, nil
	}
	cache.mu.Unlock()
	// Misses decode independently so different active runs do not serialize
	// large result parsing behind the cache lock.
	_, snap, err := decodeNativePlanCheckpoint(record, snapshot, generation, owner, true)
	if err != nil {
		return helperCheckpointMetadata{}, err
	}
	group := nativeString(snap.Metadata, "task_group")
	metadata := helperCheckpointMetadata{group: group,
		identityOnly: group == "" && snap.NativePlan != nil && snap.Package != nil && snap.Package.Dispatch != nil}
	// Keep at most one 4 MiB entry. Oversized checkpoints retain full validation
	// on every call without increasing the cache's memory bound.
	if len(record)+len(snapshot) <= 4<<20 {
		cache.mu.Lock()
		cache.valid = true
		cache.run, cache.generation, cache.owner = run, generation, owner
		cache.record, cache.snapshot, cache.group = record, snapshot, group
		cache.identityOnly = metadata.identityOnly
		cache.mu.Unlock()
	}
	return metadata, nil
}
