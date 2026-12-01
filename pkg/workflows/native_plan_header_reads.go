package workflows

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"sync"
)

// nativePlanFamilyHasMarkers classifies headers with the standard decoder.
// Unknown ordinary payloads are scanned, not decoded into Workflow/Run graphs.
// This is only a legacy fast path: any reserved marker or retained reference
// still enters the complete source-derived family verifier below.
func (s *SQLiteStore) nativePlanFamilyHasMarkers(ctx context.Context, origin string) (bool, error) {
	key := sha256.Sum256([]byte(origin))
	s.nativePlanReads.mu.Lock()
	large := s.nativePlanReads.large && s.nativePlanReads.largeOrigin == key
	s.nativePlanReads.mu.Unlock()
	if !large {
		marker, size, err := s.scanNativePlanFamilyHeaders(ctx, s.db, origin, nil)
		if err == nil && size >= nativePlanHeaderReadThreshold {
			s.nativePlanReads.mu.Lock()
			s.nativePlanReads.largeOrigin, s.nativePlanReads.large = key, true
			s.nativePlanReads.mu.Unlock()
		}
		return marker, err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var identity any
	if err := conn.Raw(func(driverConn any) error { identity = driverConn; return nil }); err != nil {
		return false, err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	marker, readErr := s.nativePlanFamilyHeadersAt(ctx, tx, identity, origin)
	return marker, errors.Join(readErr, tx.Rollback())
}

func (s *SQLiteStore) nativePlanFamilyHeadersAt(ctx context.Context, tx *sql.Tx, identity any, origin string) (bool, error) {
	var revision nativePlanHeaderReadRevision
	var definition string
	var shadowed bool
	// Reading sqlite_schema establishes the main database snapshot before its
	// connection-local revision is observed. Do not trust writable schema_version
	// counters or cache a view whose dependencies can belong to another database.
	err := tx.QueryRowContext(ctx, `SELECT total_changes(), owned.rootpage, owned.sql,
		EXISTS(SELECT 1 FROM temp.sqlite_schema WHERE name='runs' COLLATE NOCASE)
		FROM main.sqlite_schema AS owned
		WHERE owned.name='runs' AND owned.type='table'`).Scan(&revision.changes, &revision.rootPage, &definition, &shadowed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && shadowed {
		marker, _, err := s.scanNativePlanFamilyHeaders(ctx, tx, origin, nil)
		return marker, err
	}
	if err != nil {
		return false, err
	}
	// Table-valued pragma names can be shadowed by ordinary tables/views.
	if err := tx.QueryRowContext(ctx, "PRAGMA main.data_version").Scan(&revision.data); err != nil {
		return false, err
	}
	revision.schema = sha256.Sum256([]byte(definition))
	cache := &s.nativePlanReads
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.connection != identity || cache.revision != revision {
		cache.connection, cache.revision, cache.entries = identity, revision, nil
	}
	if len(cache.entries) != 0 {
		rows, err := tx.QueryContext(ctx, "SELECT id FROM runs WHERE id=? OR origin_id=?", origin, origin)
		if err != nil {
			return false, err
		}
		missing := false
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return false, err
			}
			marker, found := cache.entries[sha256.Sum256([]byte(id))]
			if !found {
				missing = true
				break
			}
			if marker {
				return true, rows.Close()
			}
		}
		readErr := rows.Err()
		closeErr := rows.Close()
		if err := errors.Join(readErr, closeErr, ctx.Err()); err != nil {
			return false, err
		}
		if !missing {
			return false, nil
		}
	}
	marker, _, err := s.scanNativePlanFamilyHeaders(ctx, tx, origin, func(id string, marker bool) {
		if cache.entries == nil || len(cache.entries) >= maxNativePlanHeaderCacheEntries {
			cache.entries = make(map[[sha256.Size]byte]bool)
		}
		cache.entries[sha256.Sum256([]byte(id))] = marker
	})
	return marker, err
}

const nativePlanHeaderReadThreshold = 1 << 20

func (s *SQLiteStore) scanNativePlanFamilyHeaders(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, origin string, retain func(string, bool)) (bool, int, error) {
	rows, err := queryer.QueryContext(ctx, "SELECT id,record,snapshot FROM runs WHERE id=? OR origin_id=?", origin, origin)
	if err != nil {
		return false, 0, err
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return false, size, err
		}
		var id string
		// Classification hashes and decodes before the next row. RawBytes avoids
		// cloning both payloads again in database/sql; no row bytes are retained.
		var record, snapshot sql.RawBytes
		if err := rows.Scan(&id, &record, &snapshot); err != nil {
			return false, size, err
		}
		if size < nativePlanHeaderReadThreshold {
			size = min(nativePlanHeaderReadThreshold, size+len(record)+len(snapshot))
		}
		marker, err := s.nativePlanHeaders.classify(ctx, id, record, snapshot)
		if err != nil {
			return false, size, err
		}
		if retain != nil {
			retain(id, marker)
		}
		if marker {
			return true, size, nil
		}
	}
	return false, size, rows.Err()
}

type nativePlanHeaderReadRevision struct {
	changes, data, rootPage int64
	schema                  [sha256.Size]byte
}

// A revision belongs to one physical SQLite connection. total_changes covers
// its own writes, data_version covers commits from other connections, and the
// actual table definition/root page cover DDL. Temporary shadows and views are
// always scanned. Cache only row header classifications; every lookup still
// reads current family membership, and the caller still checks independent
// references and performs bound verification.
type nativePlanHeaderReadCache struct {
	mu          sync.Mutex
	connection  any
	revision    nativePlanHeaderReadRevision
	entries     map[[sha256.Size]byte]bool
	largeOrigin [sha256.Size]byte
	large       bool
}
