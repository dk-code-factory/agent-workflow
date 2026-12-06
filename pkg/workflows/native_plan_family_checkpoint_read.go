package workflows

import (
	"bytes"
	"context"
)

const maxNativePlanFamilyCheckpointBytes = 64 << 20

// The initial family classification owns these private decoded checkpoints.
// A later member read must still SELECT every row and match all bytes and fence
// columns. Each entry is consumed once, before any verifier can retain aliases.
// Nothing survives this verification call or appears on a public Snapshot.
type nativePlanFamilyCheckpointRead struct {
	entries  map[string]nativePlanFamilyCheckpoint
	bytes    int
	disabled bool
}

type nativePlanFamilyCheckpoint struct {
	record, snapshot []byte
	generation       int64
	owner, origin    string
	retained         *nativePlanRetainedCheckpoint
}

func (r *nativePlanFamilyCheckpointRead) retain(id string, record, snapshot []byte, generation int64, owner, origin string, retained *nativePlanRetainedCheckpoint) {
	if r == nil || r.disabled || retained == nil {
		return
	}
	size := len(record) + len(snapshot)
	if len(r.entries) >= MaxHelperFiles || size > maxNativePlanFamilyCheckpointBytes-r.bytes {
		// Oversized observations keep the original full-decode path. They cannot
		// retain an unbounded graph or receive a partial verification result.
		r.entries = nil
		r.bytes = 0
		r.disabled = true
		return
	}
	if r.entries == nil {
		r.entries = map[string]nativePlanFamilyCheckpoint{}
	}
	r.entries[id] = nativePlanFamilyCheckpoint{bytes.Clone(record), bytes.Clone(snapshot), generation, owner, origin, retained}
	r.bytes += size
}

func (r *nativePlanFamilyCheckpointRead) take(ctx context.Context, id string, record, snapshot []byte, generation int64, owner, origin string) (*nativePlanRetainedCheckpoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.disabled {
		return nil, nil
	}
	entry, ok := r.entries[id]
	if !ok {
		return nil, nil
	}
	delete(r.entries, id)
	r.bytes -= len(entry.record) + len(entry.snapshot)
	if entry.generation != generation || entry.owner != owner || entry.origin != origin || !bytes.Equal(entry.record, record) || !bytes.Equal(entry.snapshot, snapshot) {
		return nil, nil
	}
	return entry.retained, nil
}

func (s *SQLiteStore) loadNativePlanFamilyCheckpoint(ctx context.Context, id string, observation *nativePlanFamilyCheckpointRead, retained **nativePlanRetainedCheckpoint) (*Run, Snapshot, string, error) {
	*retained = nil
	var record, snapshot []byte
	var generation int64
	var owner, origin string
	if err := s.db.QueryRowContext(ctx, "SELECT record,snapshot,generation,owner,origin_id FROM runs WHERE id=?", id).Scan(&record, &snapshot, &generation, &owner, &origin); err != nil {
		return nil, Snapshot{}, "", err
	}
	member, err := observation.take(ctx, id, record, snapshot, generation, owner, origin)
	if err != nil {
		return nil, Snapshot{}, "", err
	}
	if member != nil {
		if member.run.ID != id {
			return nil, Snapshot{}, "", nativePlanInvalid()
		}
		*retained = member
		return &member.run, member.snapshot, origin, nil
	}
	run, snap, err := decodeNativePlanCheckpointRetained(record, snapshot, generation, owner, true, retained)
	if err != nil || run.ID != id {
		return nil, snap, "", nativePlanInvalid()
	}
	return run, snap, origin, nil
}
