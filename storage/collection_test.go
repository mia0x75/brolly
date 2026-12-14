package storage

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDictionaryCollectionRetriesContention(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel %t", cancel), func(t *testing.T) {
			resetStorageState()
			t.Cleanup(resetStorageState)
			require.NoError(t, InitDB(filepath.Join(t.TempDir(), "busy.db")))
			require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{ClientIP: "192.0.2.1", Domain: "unused.example"}}))
			db, err := getDB()
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), "DELETE FROM query_logs")
			require.NoError(t, err)
			writer, err := NewBatchContext(t.Context())
			require.NoError(t, err)
			defer RollbackBatch(writer)
			ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer stop()
			if !cancel {
				ctx = t.Context()
				timer := time.AfterFunc(100*time.Millisecond, func() { RollbackBatch(writer) })
				defer timer.Stop()
			}
			err = cleanupReferences(ctx)
			if cancel {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.NoError(t, err)
				var count int
				require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM clients WHERE id<>0").Scan(&count))
				require.Zero(t, count)
				require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM entities WHERE id<>0").Scan(&count))
				require.Zero(t, count)
			}
		})
	}
}

func TestDictionaryCollectionRetainsFactsAndHistoricalLabels(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "collection.db")))
	entries := make([]*QueryLogEntry, 600)
	for i := range entries {
		entries[i] = &QueryLogEntry{ClientIP: fmt.Sprintf("MOCK_IP_%d", i), ClientName: fmt.Sprintf("MOCK_NAME_%d", i), Domain: fmt.Sprintf("expired-%d.example", i)}
	}
	require.NoError(t, BatchInsertQueryLogs(entries))
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{Timestamp: 1, ClientIP: "192.0.2.1", ClientName: " old ", Domain: "kept.example"}}, batch))
	require.NoError(t, UpsertMetrics(batch, []MetricInput{
		{Granularity: "custom", Dimension: "client", BucketStart: 1, Entity: "client", EntityLabel: "old-label"},
		{Granularity: "custom", Dimension: "client", BucketStart: 2, Entity: "client", EntityLabel: "new-label"},
	}))
	require.NoError(t, CommitBatch(batch))
	db, err := getDB()
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "DELETE FROM query_logs WHERE timestamp=0")
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, cleanupReferences(t.Context()))
	}
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM clients").Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM entities").Scan(&count))
	require.Equal(t, 5, count)
	rows, err := GetMetricSeries("client", "custom", "client", 1, 2)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "old-label", rows[0].EntityLabel)
	require.Equal(t, "new-label", rows[1].EntityLabel)
	_, err = db.ExecContext(t.Context(), "DELETE FROM query_logs; DELETE FROM metrics")
	require.NoError(t, err)
	require.NoError(t, cleanupReferences(t.Context()))
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM entities").Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM kinds").Scan(&count))
	require.Zero(t, count)
}

func TestDictionaryCollectionSkipsReusedCandidates(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "reuse.db")))
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{ClientIP: "192.0.2.1", Domain: "reused.example"}}))
	db, err := getDB()
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "DELETE FROM query_logs")
	require.NoError(t, err)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `CREATE TEMP TABLE unused_clients AS SELECT id,revision FROM clients WHERE id<>0;
		CREATE TEMP TABLE unused_entities AS SELECT id,revision FROM entities WHERE id<>0`)
	require.NoError(t, err)
	defer func() { _, _ = conn.ExecContext(t.Context(), "DROP TABLE unused_clients; DROP TABLE unused_entities") }()
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{ClientIP: "192.0.2.1", Domain: "reused.example"}}))
	for _, table := range []string{"clients", "entities"} {
		require.NoError(t, collectReferences(t.Context(), conn, table))
	}
	page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, "reused.example", page.Entries[0].Domain)
}

func TestDictionaryRollbackDoesNotReuseCachedIDs(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "rollback.db")))
	entry := []*QueryLogEntry{{ClientIP: "192.0.2.1", ClientName: "snapshot", Domain: "rollback.example", QueryType: "A"}}
	batch, err := NewBatch()
	require.NoError(t, err)
	require.NoError(t, BatchInsertQueryLogs(entry, batch))
	RollbackBatch(batch)
	db, err := getDB()
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM entities WHERE id<>0").Scan(&count))
	require.Zero(t, count)
	require.NoError(t, BatchInsertQueryLogs(entry))
	page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, "snapshot", page.Entries[0].ClientName)
}

func TestDictionaryAndFactWritesRollbackTogether(t *testing.T) {
	for _, table := range []string{clientTable, entityTable, TableQueryLogs, kindTable, TableMetrics} {
		t.Run(table, func(t *testing.T) {
			resetStorageState()
			t.Cleanup(resetStorageState)
			require.NoError(t, InitDB(filepath.Join(t.TempDir(), "atomic.db")))
			db, err := getDB()
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_write BEFORE INSERT ON %s
				BEGIN SELECT RAISE(ABORT,'test write failure'); END`, table))
			require.NoError(t, err)
			write := func() error {
				batch, err := NewBatch()
				if err != nil {
					return err
				}
				defer RollbackBatch(batch)
				if err := BatchInsertQueryLogs([]*QueryLogEntry{{ClientIP: "192.0.2.1", Domain: "atomic.example"}}, batch); err != nil {
					return err
				}
				if err := UpsertMetrics(batch, []MetricInput{{
					Dimension: DimensionDomain, Granularity: GranularityDay,
					Entity: "atomic.example", Delta: MetricsDelta{Total: 1},
				}}); err != nil {
					return err
				}

				return CommitBatch(batch)
			}
			require.ErrorContains(t, write(), "test write failure")
			for _, table := range []string{clientTable, entityTable, kindTable, TableQueryLogs, TableMetrics} {
				var count int
				condition := ""
				if table == clientTable || table == entityTable {
					condition = " WHERE id<>0"
				}
				require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table+condition).Scan(&count))
				require.Zero(t, count, table)
			}
			_, err = db.ExecContext(t.Context(), "DROP TRIGGER fail_write")
			require.NoError(t, err)
			require.NoError(t, write())
			page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
			require.NoError(t, err)
			require.Len(t, page.Entries, 1)
		})
	}
}

func TestQueryLogBatchRollbackAfterEarlierChunks(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "chunks.db")))
	db, err := getDB()
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_last BEFORE INSERT ON query_logs
		WHEN NEW.timestamp=128 BEGIN SELECT RAISE(ABORT,'last chunk failed'); END`)
	require.NoError(t, err)
	entries := make([]*QueryLogEntry, 129)
	for i := range entries {
		entries[i] = &QueryLogEntry{Timestamp: int64(i), ClientName: "snapshot", Domain: "chunks.example"}
	}
	require.ErrorContains(t, BatchInsertQueryLogs(entries), "last chunk failed")
	var logs, clients, entities int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM query_logs), (SELECT COUNT(*) FROM clients WHERE id<>0),
		(SELECT COUNT(*) FROM entities WHERE id<>0)`).Scan(&logs, &clients, &entities))
	require.Zero(t, logs)
	require.Zero(t, clients)
	require.Zero(t, entities)
	_, err = db.ExecContext(t.Context(), "DROP TRIGGER fail_last")
	require.NoError(t, err)
	require.NoError(t, BatchInsertQueryLogs(entries))
	page, err := GetQueryLogsPage(t.Context(), "", 200, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 129)
	for i, entry := range page.Entries {
		require.Equal(t, int64(128-i), entry.Timestamp)
		require.Equal(t, int64(129-i), entry.ID)
	}
}
