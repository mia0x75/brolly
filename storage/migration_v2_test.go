package storage

import (
	"database/sql"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

const legacyQueryLogsSchema = `CREATE TABLE query_logs (
	id INTEGER PRIMARY KEY,
	timestamp INTEGER NOT NULL,
	client_ip TEXT NOT NULL,
	client_name TEXT NOT NULL,
	domain TEXT NOT NULL,
	query_type TEXT NOT NULL,
	response_type TEXT NOT NULL,
	reason TEXT NOT NULL,
	duration_ms INTEGER NOT NULL
)`

func TestQueryLogIDsSurviveCleanupAndRestart(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "cursor.db")
	require.NoError(t, InitDB(path))
	old := time.Now().AddDate(0, -3, 0).UnixMilli()
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{
		{Timestamp: old, Domain: "old-a.test"},
		{Timestamp: old, Domain: "old-b.test"},
		{Timestamp: old, Domain: "old-c.test"},
	}))
	page, err := GetQueryLogsPage(t.Context(), "", 1, "", "", "", "")
	require.NoError(t, err)
	require.True(t, page.HasMore)
	cursor := page.NextCursor
	lastID := page.Entries[0].ID
	result, err := CleanUp(1)
	require.NoError(t, err)
	require.Equal(t, 3, result.QueryLogsDeleted)

	for range 2 {
		require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{Domain: "new.test"}}))
		page, err = GetQueryLogsPage(t.Context(), cursor, 10, "", "", "", "")
		require.NoError(t, err)
		require.Empty(t, page.Entries, "an old cursor must not return new rows")
		page, err = GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
		require.NoError(t, err)
		require.Len(t, page.Entries, 1)
		require.Greater(t, page.Entries[0].ID, lastID)
		lastID = page.Entries[0].ID
		_, err = CleanUp(1)
		require.NoError(t, err)
		require.NoError(t, CloseDB())
		require.NoError(t, InitDB(path))
	}
}

func TestQueryLogIDMigration(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy := openLegacyQueryLogs(t, path)
	ids := []int64{-7, 0, 42, 1<<53 + 1}
	for _, id := range ids {
		_, err := legacy.ExecContext(t.Context(), `INSERT INTO query_logs
			(id, timestamp, client_ip, client_name, domain, query_type, response_type, reason, duration_ms)
			VALUES (?, 123, 'MOCK_IP', 'MOCK_CLIENT', 'legacy.test', 'AAAA', 'BLOCKED', 'MOCK_REASON', 17)`, id)
		require.NoError(t, err)
	}
	require.NoError(t, legacy.Close())

	for range 2 {
		require.NoError(t, InitDB(path))
		page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
		require.NoError(t, err)
		require.Len(t, page.Entries, len(ids))
		for i, id := range ids {
			require.Equal(t, &QueryLogReadEntry{
				ID: id, Timestamp: 123, ClientIP: "MOCK_IP", ClientName: "MOCK_CLIENT",
				Domain: "legacy.test", QueryType: "AAAA", ResponseType: "BLOCKED",
				Reason: "MOCK_REASON", DurationMs: 17,
			}, page.Entries[len(ids)-1-i])
		}
		conn, err := getDB()
		require.NoError(t, err)
		assertQueryLogsVersionAndIndex(t, conn, schemaVersion())
		require.NoError(t, CloseDB())
	}
	require.NoError(t, InitDB(path))
	result, err := CleanUp(1)
	require.NoError(t, err)
	require.Equal(t, len(ids), result.QueryLogsDeleted)
	require.NoError(t, CloseDB())
	require.NoError(t, InitDB(path))
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{Domain: "after-migration.test"}}))
	page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, ids[len(ids)-1]+1, page.Entries[0].ID)
}

func TestQueryLogIDMigrationRollback(t *testing.T) {
	for _, stage := range []string{"copy_v2", "index_v2", "swap_v2", "copy_v4", "swap_v4", "version", "commit"} {
		t.Run(stage, func(t *testing.T) {
			conn := openLegacyQueryLogs(t, filepath.Join(t.TempDir(), "rollback.db"))
			_, err := conn.ExecContext(t.Context(), `INSERT INTO query_logs
				(id, timestamp, client_ip, client_name, domain, query_type, response_type, reason, duration_ms)
				VALUES (42, 123, '', '', 'rollback.test', 'A', 'RESOLVED', '', 17)`)
			require.NoError(t, err)
			setMigrationFailure(t, conn, stage)
			migrationErr := ensureSchema(conn)
			require.Error(t, migrationErr)
			if stage == "copy_v2" || stage == "index_v2" || stage == "swap_v2" {
				require.ErrorContains(t, migrationErr, "migrate SQLite schema to v2")
			}
			if stage == "copy_v4" || stage == "swap_v4" {
				require.ErrorContains(t, migrationErr, "migrate SQLite schema to v4")
			}
			setMigrationFailure(t, conn, "")
			assertQueryLogsVersionAndIndex(t, conn, 1)
			var schema string
			require.NoError(t, conn.QueryRowContext(t.Context(),
				"SELECT sql FROM sqlite_schema WHERE name = 'query_logs'").Scan(&schema))
			require.Equal(t, legacyQueryLogsSchema, schema)
			var id, count int
			require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT id FROM query_logs").Scan(&id))
			require.Equal(t, 42, id)
			require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema
				WHERE name IN ('query_logs_v2', 'query_logs_legacy', 'sqlite_sequence', 'metrics',
					'clients', 'entities', 'kinds')`).Scan(&count))
			require.Zero(t, count)
			require.NoError(t, ensureSchema(conn))
			assertQueryLogsVersionAndIndex(t, conn, schemaVersion())
		})
	}
}

func TestV3MigrationRollback(t *testing.T) {
	conn, err := openSQLite(filepath.Join(t.TempDir(), "v2.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), legacyLogSchema+legacyMetricSchema+"PRAGMA user_version=2")
	require.NoError(t, err)

	setMigrationFailure(t, conn, "v3_index")
	require.ErrorContains(t, ensureSchema(conn), "migrate SQLite schema to v3")
	setMigrationFailure(t, conn, "")
	assertQueryLogsVersionAndIndex(t, conn, 2)
	var indexes int
	require.NoError(t, conn.QueryRowContext(t.Context(),
		"SELECT count(*) FROM sqlite_schema WHERE name='idx_metrics_entity'").Scan(&indexes))
	require.Zero(t, indexes)
	require.NoError(t, ensureSchema(conn))
	assertQueryLogsVersionAndIndex(t, conn, schemaVersion())
}

func TestQueryLogIDsAtInt64Limit(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "limit.db")
	conn := openLegacyQueryLogs(t, path)
	_, err := conn.ExecContext(t.Context(), `INSERT INTO query_logs
		(id, timestamp, client_ip, client_name, domain, query_type, response_type, reason, duration_ms)
		VALUES (?, 0, '', '', 'limit.test', 'A', 'RESOLVED', '', 0)`, int64(math.MaxInt64-1))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoError(t, InitDB(path))

	batch, err := NewBatch()
	require.NoError(t, err)
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{Domain: "rolled-back.test"}}, batch))
	RollbackBatch(batch)
	require.Error(t, BatchInsertQueryLogs([]*QueryLogEntry{
		{Domain: "rolled-back-last-id.test"}, {Domain: "exhausted-batch.test"},
	}))
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{Domain: "last-id.test"}}))
	page, err := GetQueryLogsPage(t.Context(), "", 1, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, int64(math.MaxInt64), page.Entries[0].ID)
	_, err = CleanUp(1)
	require.NoError(t, err)
	require.NoError(t, CloseDB())
	require.NoError(t, InitDB(path))
	err = BatchInsertQueryLogs([]*QueryLogEntry{{Domain: "exhausted.test"}})
	var sqliteErr sqlite3.Error
	require.ErrorAs(t, err, &sqliteErr)
	require.Equal(t, sqlite3.ErrFull, sqliteErr.Code)
	page, err = GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Empty(t, page.Entries)
}

func TestQueryLogIDMigrationPreservesMaxInt64(t *testing.T) {
	conn := openLegacyQueryLogs(t, filepath.Join(t.TempDir(), "max-id.db"))
	_, err := conn.ExecContext(t.Context(), `INSERT INTO query_logs
		(id, timestamp, client_ip, client_name, domain, query_type, response_type, reason, duration_ms)
		VALUES (?, 0, '', '', 'max-id.test', 'A', 'RESOLVED', '', 0)`, int64(math.MaxInt64))
	require.NoError(t, err)
	require.NoError(t, ensureSchema(conn))
	var id int64
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT id FROM query_logs").Scan(&id))
	require.Equal(t, int64(math.MaxInt64), id)
	assertQueryLogsVersionAndIndex(t, conn, schemaVersion())
	_, err = conn.ExecContext(t.Context(), insertQueryLogSQL, 0, 0, 0, 1, "", 1, "", "", 0)
	var sqliteErr sqlite3.Error
	require.ErrorAs(t, err, &sqliteErr)
	require.Equal(t, sqlite3.ErrFull, sqliteErr.Code)
}

func openLegacyQueryLogs(t *testing.T, path string) *sql.DB {
	t.Helper()
	conn, err := openSQLite(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(t.Context(), legacyQueryLogsSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "CREATE INDEX idx_query_logs_timestamp ON query_logs (timestamp)")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "PRAGMA user_version = 1")
	require.NoError(t, err)

	return conn
}

func assertQueryLogsVersionAndIndex(t *testing.T, conn *sql.DB, version int) {
	t.Helper()
	var got int
	require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&got))
	require.Equal(t, version, got)
	var column string
	require.NoError(t, conn.QueryRowContext(t.Context(),
		"SELECT name FROM pragma_index_info('idx_query_logs_timestamp')").Scan(&column))
	require.Equal(t, "timestamp", column)
}

func setMigrationFailure(t *testing.T, conn *sql.DB, stage string) {
	t.Helper()
	conn.SetMaxOpenConns(1)
	raw, err := conn.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, raw.Raw(func(driverConn any) error {
		sqlite, ok := driverConn.(*sqlite3.SQLiteConn)
		require.True(t, ok)
		sqlite.RegisterAuthorizer(func(op int, first, second, _ string) int {
			if denyMigrationAction(stage, op, first, second) {
				return sqlite3.SQLITE_DENY
			}

			return sqlite3.SQLITE_OK
		})
		sqlite.RegisterCommitHook(func() int {
			if stage == "commit" {
				return 1
			}

			return 0
		})

		return nil
	}))
	require.NoError(t, raw.Close())
}

func denyMigrationAction(stage string, op int, first, second string) bool {
	switch stage {
	case "index_v2":
		return op == sqlite3.SQLITE_CREATE_INDEX && first == "idx_query_logs_timestamp"
	case "v3_index":
		return op == sqlite3.SQLITE_CREATE_INDEX && first == "idx_metrics_entity"
	case "copy_v2":
		return op == sqlite3.SQLITE_INSERT && first == "query_logs_v2"
	case "copy_v4":
		return op == sqlite3.SQLITE_INSERT && first == "query_logs"
	case "swap_v2":
		return op == sqlite3.SQLITE_DROP_TABLE && first == "query_logs"
	case "swap_v4":
		return op == sqlite3.SQLITE_DROP_TABLE && first == "query_logs_legacy"
	case "version":
		return op == sqlite3.SQLITE_PRAGMA && first == "user_version" && second != ""
	default:
		return false
	}
}
