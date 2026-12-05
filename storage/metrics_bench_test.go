package storage

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkClientMetricSeries(b *testing.B) {
	conn, err := sql.Open("sqlite3", filepath.Join(b.TempDir(), "metrics.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, conn.Close()) })
	require.NoError(b, ensureSchema(conn))
	_, err = conn.ExecContext(b.Context(), `INSERT INTO kinds(granularity,dimension) VALUES('hour','client');
		WITH RECURSIVE clients(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM clients WHERE n<999)
		INSERT INTO entities(value) SELECT printf('client-%03d',n) FROM clients;
		WITH RECURSIVE
		clients(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM clients WHERE n<999),
		buckets(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM buckets WHERE n<719)
		INSERT INTO metrics (kind_id, bucket_start, entity_id, total)
		SELECT k.id, buckets.n, e.id, 1
		FROM buckets CROSS JOIN clients JOIN entities e ON e.value=printf('client-%03d',clients.n)
		CROSS JOIN kinds k`)
	require.NoError(b, err)
	query, args := metricSeriesQuery(DimensionClient, GranularityHour, "client-042", 0, 719)
	b.ReportAllocs()
	for b.Loop() {
		rows, err := conn.QueryContext(b.Context(), query, args...)
		require.NoError(b, err)
		result, err := scanMetricRows(rows)
		require.NoError(b, err)
		require.Len(b, result, 720)
	}
}
