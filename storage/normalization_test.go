package storage

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Frozen legacy DDL prevents current schema changes from silently changing upgrade fixtures.
const legacyLogSchema = `CREATE TABLE query_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp INTEGER NOT NULL,
	client_ip TEXT NOT NULL, client_name TEXT NOT NULL, domain TEXT NOT NULL,
	query_type TEXT NOT NULL, response_type TEXT NOT NULL, reason TEXT NOT NULL,
	duration_ms INTEGER NOT NULL);
	CREATE INDEX idx_query_logs_timestamp ON query_logs(timestamp);`

const legacyMetricSchema = `CREATE TABLE metrics (
	granularity TEXT NOT NULL, dimension TEXT NOT NULL, bucket_start INTEGER NOT NULL,
	entity TEXT NOT NULL, entity_label TEXT NOT NULL DEFAULT '',
	total INTEGER NOT NULL DEFAULT 0, blocked INTEGER NOT NULL DEFAULT 0,
	cached INTEGER NOT NULL DEFAULT 0, forwarded INTEGER NOT NULL DEFAULT 0,
	filtered INTEGER NOT NULL DEFAULT 0, local INTEGER NOT NULL DEFAULT 0,
	other INTEGER NOT NULL DEFAULT 0, dropped INTEGER NOT NULL DEFAULT 0,
	errors INTEGER NOT NULL DEFAULT 0, total_latency_ms INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(granularity, dimension, bucket_start, entity)) WITHOUT ROWID;`

func TestNewerSchemaIsRefusedWithoutMigration(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "newer.db")
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	newer := schemaVersion() + 1
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`PRAGMA user_version = %d;
		CREATE TABLE marker (value TEXT);
		INSERT INTO marker VALUES ('preserved')`, newer))
	require.NoError(t, err)

	require.ErrorContains(t, InitDB(path), "newer than this binary supports")
	var version int
	require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	require.Equal(t, newer, version)
	var marker string
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT value FROM marker").Scan(&marker))
	require.Equal(t, "preserved", marker)
	var tables int
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&tables))
	require.Equal(t, 1, tables)
}

func TestNormalizedStorageRoundTrip(t *testing.T) {
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "normalized.db")))
	t.Cleanup(func() { require.NoError(t, CloseDB()) })
	entries := []*QueryLogEntry{
		{Timestamp: 1, ClientIP: "2001:db8::1", ClientName: " old ", Domain: "Ä.example.", QueryType: "AAAA", ResponseType: "RESOLVED", Reason: "dynamic reason"},
		{Timestamp: 2, ClientIP: "2001:db8::1", ClientName: "new", Domain: "Ä.example.", QueryType: "TYPE65000", ResponseType: "future", Reason: "rule: test"},
		{Timestamp: 3, ClientIP: "192.0.2.1", ClientName: "new", Domain: "", QueryType: "a", ResponseType: ""},
	}
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	require.NoError(t, BatchInsertQueryLogs(entries, batch))
	require.NoError(t, UpsertMetrics(batch, []MetricInput{
		{Dimension: "custom", Granularity: "odd", BucketStart: 1, Entity: "z", EntityLabel: "a", Delta: MetricsDelta{Total: 1}},
		{Dimension: "custom", Granularity: "odd", BucketStart: 1, Entity: "a", EntityLabel: "z", Delta: MetricsDelta{Total: 2}},
		{Dimension: "custom", Granularity: "odd", BucketStart: 2, Entity: "z", EntityLabel: "z", Delta: MetricsDelta{Total: 3}},
	}))
	require.NoError(t, CommitBatch(batch))
	page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, len(entries))
	for i, want := range entries {
		got := page.Entries[len(entries)-1-i]
		require.Equal(t, want.ClientIP, got.ClientIP)
		require.Equal(t, want.ClientName, got.ClientName)
		require.Equal(t, want.Domain, got.Domain)
		require.Equal(t, want.QueryType, got.QueryType)
		require.Equal(t, want.ResponseType, got.ResponseType)
		require.Equal(t, want.Reason, got.Reason)
	}
	series, err := GetMetricSeries("custom", "odd", "", 1, 2)
	require.NoError(t, err)
	require.Len(t, series, 3)
	require.Equal(t, "a", series[0].Entity)
	top, err := GetTopEntities("custom", "odd", 1, 2)
	require.NoError(t, err)
	require.Equal(t, "z", top[0].Label)
	conn, err := getDB()
	require.NoError(t, err)
	var clients, kinds, domains int
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM clients WHERE id <> 0").Scan(&clients))
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM kinds").Scan(&kinds))
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM entities WHERE value='Ä.example.'").Scan(&domains))
	require.Equal(t, 3, clients)
	require.Equal(t, 1, kinds)
	require.Equal(t, 1, domains)
}

func TestNormalizedUpgradePreservesHighWater(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		for _, empty := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/empty=%t", version, empty), func(t *testing.T) {
				conn, err := openSQLite(filepath.Join(t.TempDir(), "upgrade.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, conn.Close()) })
				schema := legacyLogSchema + legacyMetricSchema
				switch version {
				case 1:
					schema = legacyQueryLogsSchema + `; CREATE INDEX idx_query_logs_timestamp ON query_logs(timestamp);` + legacyMetricSchema
				case 3:
					schema += `CREATE INDEX idx_metrics_entity ON metrics(granularity, dimension, entity, bucket_start);`
				}
				_, err = conn.ExecContext(t.Context(), schema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `INSERT INTO query_logs VALUES
					(9007199254741001,1,'2001:db8::1',' old ','Ä.example.','AAAA','RESOLVED','dynamic reason',7),
					(9007199254741101,2,'','','','a','future','',0);
					DELETE FROM query_logs WHERE id=9007199254741101;
					INSERT INTO metrics(granularity,dimension,bucket_start,entity,entity_label,total,other)
					VALUES('window_state','meta',0,'window_7d','z',12,1),('odd','custom',1,'z','a',9,0);`)
				require.NoError(t, err)
				if empty {
					_, err = conn.ExecContext(t.Context(), "DELETE FROM query_logs")
					require.NoError(t, err)
				}
				_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version=%d", version))
				require.NoError(t, err)
				require.NoError(t, ensureSchema(conn))
				var current int
				require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&current))
				require.Equal(t, schemaVersion(), current)
				var high int64
				require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT seq FROM sqlite_sequence WHERE name='query_logs'").Scan(&high))
				want := int64(9007199254741101)
				if version == 1 {
					// Without AUTOINCREMENT only the largest surviving ID is available.
					want = 9007199254741001
					if empty {
						want = 0
					}
				}
				require.Equal(t, want, high)
				var columns string
				require.NoError(t, conn.QueryRowContext(t.Context(),
					`SELECT group_concat(name ORDER BY seqno) FROM pragma_index_info('idx_metrics_entity')`).Scan(&columns))
				require.Equal(t, "kind_id,entity_id,bucket_start", columns)
				var total, complete int
				require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT total,other FROM metrics
					WHERE kind_id=(SELECT id FROM kinds WHERE granularity='window_state' AND dimension='meta')`).Scan(&total, &complete))
				require.Equal(t, 12, total)
				require.Equal(t, 1, complete)
				require.NoError(t, ensureSchema(conn))
			})
		}
	}
}
