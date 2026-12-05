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
	_, err = conn.ExecContext(b.Context(), `WITH RECURSIVE
		clients(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM clients WHERE n<999),
		buckets(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM buckets WHERE n<719)
		INSERT INTO metrics (granularity, dimension, bucket_start, entity, total)
		SELECT 'hour', 'client', buckets.n, printf('client-%03d', clients.n), 1
		FROM buckets CROSS JOIN clients`)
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
