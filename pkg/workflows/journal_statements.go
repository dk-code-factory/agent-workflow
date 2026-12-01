package workflows

import (
	"context"
	"database/sql"
	"sync"
)

type journalStatement int

const (
	admitInvocationStatement journalStatement = iota
	updateInvocationStatement
	checkpointTaskGroupStatement
	nativePlanOriginStatement
	nativePlanReferencesStatement
	actionAttemptsStatement
	nativePlanFamilyScanStatement
	nativePlanFamilyMembersStatement
	nativePlanFamilyRowStatement
	nativePlanSchemaStatement
	nativePlanDataVersionStatement
)

var journalQueries = [...]string{
	`INSERT INTO invocations(id,run_id,generation,state,record,updated) SELECT ?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM runs r JOIN executions e ON e.run_id=r.id AND e.generation=r.generation WHERE r.id=? AND r.generation=? AND r.owner=? AND r.status='running' AND e.finalizing=0)`,
	`UPDATE invocations SET state=?,record=?,updated=? WHERE id=? AND run_id=? AND generation=? AND (state!='cleaned' OR ?='cleaned')`,
	`SELECT record,snapshot,generation,owner FROM runs WHERE id=?`,
	`SELECT origin_id FROM runs WHERE id=?`,
	`SELECT DISTINCT a.manifest
		FROM (SELECT DISTINCT h.asset_origin,h.asset_id FROM run_helper_assets h
			JOIN runs r ON r.id=h.run_id WHERE r.id=? OR r.origin_id=?) refs
		JOIN helper_assets a ON refs.asset_origin=a.origin_id AND refs.asset_id=a.id`,
	`SELECT a.record FROM action_attempts a JOIN attempts t ON t.id=a.attempt_id JOIN runs r ON r.id=t.run_id WHERE r.id=? OR r.origin_id=? ORDER BY a.rowid`,
	`SELECT id,record,snapshot FROM runs WHERE id=? OR origin_id=?`,
	`SELECT id FROM runs WHERE id=? OR origin_id=?`,
	`SELECT record,snapshot FROM main.runs WHERE id=?`,
	`SELECT total_changes(), owned.rootpage, owned.sql,
		EXISTS(SELECT 1 FROM temp.sqlite_schema WHERE name='runs' COLLATE NOCASE)
		FROM main.sqlite_schema AS owned
		WHERE owned.name='runs' AND owned.type='table'`,
	`PRAGMA main.data_version`,
}

// Cache only these fixed statements, never their parameters or results.
// database/sql binds a prepared statement to the transaction's connection and
// closes its native statements with the owning DB. Every execution still reads
// current checkpoints, family links and ownership inside the original boundary.
type journalStatementCache struct {
	mu         sync.Mutex
	statements [len(journalQueries)]*sql.Stmt
}

func (s *SQLiteStore) journalStatement(ctx context.Context, which journalStatement) (*sql.Stmt, error) {
	cache := s.journalSQL
	cache.mu.Lock()
	if statement := cache.statements[which]; statement != nil {
		cache.mu.Unlock()
		return statement, nil
	}
	cache.mu.Unlock()
	// Preparing may wait for this store's single connection. Do not hold the
	// cache lock while waiting: another canceled caller must return promptly.
	statement, err := s.db.PrepareContext(ctx, journalQueries[which])
	if err != nil {
		// Cancellation or an unavailable historical schema must not poison a
		// future call after its context or schema has been repaired.
		return nil, err
	}
	cache.mu.Lock()
	if existing := cache.statements[which]; existing != nil {
		cache.mu.Unlock()
		_ = statement.Close()
		return existing, nil
	}
	cache.statements[which] = statement
	cache.mu.Unlock()
	return statement, nil
}

// A transaction already owns the store's single connection. Bind statements
// warmed before BeginTx, or use the original query when a direct caller has
// not warmed them. Never prepare through DB while holding that connection.
func (s *SQLiteStore) journalRows(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, which journalStatement, args ...any) (*sql.Rows, error) {
	if tx, ok := queryer.(*sql.Tx); ok {
		s.journalSQL.mu.Lock()
		statement := s.journalSQL.statements[which]
		s.journalSQL.mu.Unlock()
		if statement == nil {
			return tx.QueryContext(ctx, journalQueries[which], args...)
		}
		bound := tx.StmtContext(ctx, statement)
		defer bound.Close()
		return bound.QueryContext(ctx, args...)
	}
	if db, ok := queryer.(*sql.DB); !ok || db != s.db {
		return queryer.QueryContext(ctx, journalQueries[which], args...)
	}
	statement, err := s.journalStatement(ctx, which)
	if err != nil {
		return nil, err
	}
	return statement.QueryContext(ctx, args...)
}

func (s *SQLiteStore) journalTxRow(ctx context.Context, tx *sql.Tx, which journalStatement, args ...any) *sql.Row {
	s.journalSQL.mu.Lock()
	statement := s.journalSQL.statements[which]
	s.journalSQL.mu.Unlock()
	if statement == nil {
		return tx.QueryRowContext(ctx, journalQueries[which], args...)
	}
	bound := tx.StmtContext(ctx, statement)
	defer bound.Close()
	return bound.QueryRowContext(ctx, args...)
}
