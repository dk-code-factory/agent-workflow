package workflows

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"sync"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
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
	// Prepare outside the read transaction: this store has one connection.
	// Each execution still observes the current schema, version and members.
	for _, which := range []journalStatement{nativePlanSchemaStatement, nativePlanDataVersionStatement, nativePlanFamilyMembersStatement, nativePlanFamilyRowStatement} {
		if _, err := s.journalStatement(ctx, which); err != nil {
			return false, err
		}
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var identity any
	if err := conn.Raw(func(driverConn any) error {
		identity = driverConn
		s.nativePlanReads.trackWrites(driverConn)
		return nil
	}); err != nil {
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
	err := s.journalTxRow(ctx, tx, nativePlanSchemaStatement).Scan(&revision.changes, &revision.rootPage, &definition, &shadowed)
	if errors.Is(err, sql.ErrNoRows) || err == nil && shadowed {
		marker, _, err := s.scanNativePlanFamilyHeaders(ctx, tx, origin, nil)
		return marker, err
	}
	if err != nil {
		return false, err
	}
	// Table-valued pragma names can be shadowed by ordinary tables/views.
	if err := s.journalTxRow(ctx, tx, nativePlanDataVersionStatement).Scan(&revision.data); err != nil {
		return false, err
	}
	revision.schema = sha256.Sum256([]byte(definition))
	cache := &s.nativePlanReads
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.connection == identity && cache.tracked {
		if cache.revision.schema != revision.schema {
			var err error
			cache.keyColumn, err = nativePlanHeaderKeyColumn(ctx, tx)
			if err != nil {
				return false, err
			}
		}
		if cache.keyColumn {
			// The pre-update hook evicts exactly the affected run IDs, including
			// writes later rolled back. Events and invocation writes keep siblings.
			revision.changes = 0
		}
	}
	if cache.connection != identity || cache.revision != revision {
		cache.connection, cache.revision, cache.entries = identity, revision, nil
	}
	if cache.tracked && cache.keyColumn {
		return s.readNativePlanFamilyHeaders(ctx, tx, origin)
	}
	if len(cache.entries) != 0 {
		rows, err := s.journalRows(ctx, tx, nativePlanFamilyMembersStatement, origin, origin)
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
	marker, _, err := s.scanNativePlanFamilyHeaders(ctx, tx, origin, cache.retain)
	return marker, err
}

// Hooks read only column zero. Unexpected/reordered schemas retain the complete
// write-counter fast path instead of trusting an unrelated value as the run ID.
func nativePlanHeaderKeyColumn(ctx context.Context, tx *sql.Tx) (bool, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA main.table_xinfo('runs')")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	valid := false
	for rows.Next() {
		var cid, notNull, primary, hidden int
		var name, kind string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primary, &hidden); err != nil {
			return false, err
		}
		if cid == 0 {
			valid = name == "id" && strings.EqualFold(kind, "TEXT") && primary == 1 && hidden == 0
		} else if primary != 0 {
			valid = false
		}
	}
	return valid, rows.Err()
}

// The caller holds the cache lock and a single read snapshot. Membership is
// always read; only a missing/invalidated row needs its full checkpoint blobs.
func (s *SQLiteStore) readNativePlanFamilyHeaders(ctx context.Context, tx *sql.Tx, origin string) (bool, error) {
	rows, err := s.journalRows(ctx, tx, nativePlanFamilyMembersStatement, origin, origin)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	cache := &s.nativePlanReads
	var missing []string
	knownMarker := false
	const maxIndividualReads = 16
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, err
		}
		key := sha256.Sum256([]byte(id))
		marker, found := cache.entries[key]
		if !found {
			missing = append(missing, id)
			if len(missing) > maxIndividualReads {
				break
			}
		}
		if marker {
			knownMarker = true
			break
		}
	}
	if err := errors.Join(rows.Err(), rows.Close(), ctx.Err()); err != nil {
		return false, err
	}
	// Cold/evicted families use one streaming query rather than a separate
	// statement per sibling. The pending-ID list has a fixed small bound.
	if len(missing) > maxIndividualReads {
		marker, _, err := s.scanNativePlanFamilyHeaders(ctx, tx, origin, cache.retain)
		return marker, err
	}
	for _, id := range missing {
		payload, err := s.journalRows(ctx, tx, nativePlanFamilyRowStatement, id)
		if err != nil {
			return false, err
		}
		if !payload.Next() {
			return false, errors.Join(payload.Err(), sql.ErrNoRows, payload.Close())
		}
		var record, snapshot sql.RawBytes
		if err := payload.Scan(&record, &snapshot); err != nil {
			payload.Close()
			return false, err
		}
		marker, err := s.nativePlanHeaders.classify(ctx, id, record, snapshot)
		if err := errors.Join(err, payload.Close()); err != nil {
			return false, err
		}
		cache.retain(id, marker)
		if marker {
			return true, nil
		}
	}
	return knownMarker, ctx.Err()
}

// The caller holds c.mu. Payloads and unbounded identifiers are never retained.
func (c *nativePlanHeaderReadCache) retain(id string, marker bool) {
	if c.entries == nil || len(c.entries) >= maxNativePlanHeaderCacheEntries {
		c.entries = make(map[[sha256.Size]byte]bool)
	}
	c.entries[sha256.Sum256([]byte(id))] = marker
}

const nativePlanHeaderReadThreshold = 1 << 20

func (s *SQLiteStore) scanNativePlanFamilyHeaders(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, origin string, retain func(string, bool)) (bool, int, error) {
	rows, err := s.journalRows(ctx, queryer, nativePlanFamilyScanStatement, origin, origin)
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

// A revision belongs to one physical SQLite connection. A pre-update hook covers
// local run writes (total_changes is the fallback). data_version covers external
// commits, and the actual table definition/root page cover DDL. Shadows and views are
// always scanned. Cache only row header classifications; every lookup still
// reads current family membership, and the caller still checks independent
// references and performs bound verification.
type nativePlanHeaderReadCache struct {
	mu          sync.Mutex
	connection  any
	tracked     bool
	keyColumn   bool
	revision    nativePlanHeaderReadRevision
	entries     map[[sha256.Size]byte]bool
	largeOrigin [sha256.Size]byte
	large       bool
}

func (c *nativePlanHeaderReadCache) trackWrites(connection any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connection == connection {
		return
	}
	c.connection, c.revision, c.entries = connection, nativePlanHeaderReadRevision{}, nil
	c.tracked, c.keyColumn = false, false
	hooks, ok := connection.(sqlite.HookRegisterer)
	if !ok {
		return
	}
	hooks.RegisterPreUpdateHook(func(data sqlite.SQLitePreUpdateData) {
		if data.DatabaseName != "main" || !strings.EqualFold(data.TableName, "runs") {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		invalidate := func(read func(...any) error) {
			var values [1]any
			if err := read(values[:]...); err != nil {
				c.entries = nil
				return
			}
			id, ok := values[0].(string)
			if !ok {
				c.entries = nil
				return
			}
			delete(c.entries, sha256.Sum256([]byte(id)))
		}
		if data.Op != sqlite3.SQLITE_INSERT {
			invalidate(data.Old)
		}
		if data.Op != sqlite3.SQLITE_DELETE {
			invalidate(data.New)
		}
	})
	c.tracked = true
}
