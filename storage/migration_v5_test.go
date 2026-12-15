package storage

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestV4ToLatestUpgrade(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "v4.db")
	ctx := t.Context()
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, normalizedSchema)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `PRAGMA user_version=4;
 CREATE INDEX IF NOT EXISTS idx_query_logs_timestamp ON query_logs(timestamp);
 CREATE INDEX IF NOT EXISTS idx_metrics_entity ON metrics(kind_id,entity_id,bucket_start);
 INSERT INTO entities(id,value) VALUES(11,'Kiosk.example');
 INSERT INTO clients(id,ip,name) VALUES(17,'2001:db8::1','客厅 TV');
 INSERT INTO query_logs(id,timestamp,domain_id,client_id,reason,duration_ms) VALUES(42,1,11,17,'',7);
 CREATE TABLE log_clients(conflict TEXT)`)
	require.NoError(t, err)
	require.ErrorContains(t, InitDB(path), "migrate SQLite schema to v5")
	assertQueryLogsVersionAndIndex(t, db, 4)
	_, err = db.ExecContext(ctx, "DROP TABLE log_clients")
	require.NoError(t, err)
	for range 2 {
		_, err = db.ExecContext(ctx, "DROP INDEX idx_query_logs_timestamp; DROP INDEX idx_metrics_entity")
		require.NoError(t, err)
		require.NoError(t, InitDB(path))
		assertQueryLogsVersionAndIndex(t, db, schemaVersion())
		var count int
		require.NoError(t, db.QueryRowContext(ctx,
			"SELECT count(*) FROM sqlite_schema WHERE name='idx_metrics_entity'").Scan(&count))
		require.Equal(t, 1, count)
		for _, f := range []queryLogFilter{{client: "客"}, {search: "ki"}, {search: "K", client: "tv"}} {
			p, err := GetQueryLogsPage(ctx, "", 1, f.search, "", f.client, "")
			require.NoError(t, err)
			require.Len(t, p.Entries, 1)
			require.Equal(t, int64(42), p.Entries[0].ID)
			require.Equal(t, "客厅 TV", p.Entries[0].ClientName)
		}
		require.NoError(t, CloseDB())
	}
}

func TestV5FilterPlans(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "plan.db")))
	db, err := getDB()
	require.NoError(t, err)
	for _, f := range []queryLogFilter{{search: "a"}, {client: "b"}, {search: "a", client: "b"}} {
		q, args, err := queryLogsPageQuery("", 10, f)
		require.NoError(t, err)
		plan := metricSeriesPlan(t.Context(), t, db, q, args)
		require.NotContains(t, plan, "SCAN entities")
		require.NotContains(t, plan, "SCAN clients")
		if f.search != "" {
			require.Contains(t, plan, "idx_query_logs_domain")
		} else {
			require.Contains(t, plan, "log_clients VIRTUAL TABLE INDEX")
			require.Contains(t, plan, "USING INTEGER PRIMARY KEY")
		}
	}
}

func TestSearchIndexLifecycle(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	ctx := t.Context()
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "lifecycle.db")))
	entries := []*QueryLogEntry{{Domain: "aaaa.example", ClientName: "Lab-A"}, {Domain: "other.example", ClientName: "Lab-B"}}
	require.NoError(t, BatchInsertQueryLogs(entries))
	batch, err := NewBatchContext(ctx)
	require.NoError(t, err)
	require.NoError(t, BatchInsertQueryLogsContext(ctx, entries, batch))
	RollbackBatch(batch)
	page, err := GetQueryLogsPage(ctx, "", 1, "", "", "lab", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, "Lab-B", page.Entries[0].ClientName)
	require.True(t, page.HasMore)
	older, err := GetQueryLogsPage(ctx, page.NextCursor, 1, "", "", "lab", "")
	require.NoError(t, err)
	require.Len(t, older.Entries, 1)
	require.Equal(t, "Lab-A", older.Entries[0].ClientName)
	require.False(t, older.HasMore)
	db, err := getDB()
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "DELETE FROM query_logs WHERE id=?", older.Entries[0].ID)
	require.NoError(t, err)
	require.NoError(t, cleanupReferences(ctx))
	for _, q := range []string{
		"SELECT count(*) FROM log_clients WHERE log_clients MATCH 'c1'",
		"SELECT count(*) FROM client_search WHERE client_search MATCH '\"u2d u61\"'",
		"SELECT count(*) FROM entity_search WHERE entity_search MATCH '\"u61 u61 u61\"'",
	} {
		var count int
		require.NoError(t, db.QueryRowContext(ctx, q).Scan(&count))
		require.Zero(t, count)
	}
}
