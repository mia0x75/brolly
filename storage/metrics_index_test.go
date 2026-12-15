package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetricSeriesEntityIndex(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		name := "fresh"
		if upgrade {
			name = "version_2"
		}
		t.Run(name, func(t *testing.T) {
			conn, err := openSQLite(filepath.Join(t.TempDir(), "metrics.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			if upgrade {
				_, err = conn.ExecContext(t.Context(), legacyLogSchema+legacyMetricSchema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), "PRAGMA user_version = 2")
				require.NoError(t, err)
			}
			require.NoError(t, ensureSchema(conn))
			tx, err := conn.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NoError(t, UpsertMetrics(Batch{tx: tx}, []MetricInput{
				{Granularity: "hour", Dimension: "client", BucketStart: 100, Entity: "client-b", Delta: MetricsDelta{Total: 9}},
				{Granularity: "hour", Dimension: "client", BucketStart: 100, Entity: "client-a", Delta: MetricsDelta{Total: 1}},
				{Granularity: "hour", Dimension: "client", BucketStart: 200, Entity: "client-a", Delta: MetricsDelta{Total: 2}},
				{Granularity: "hour", Dimension: "client", BucketStart: 300, Entity: "client-a", Delta: MetricsDelta{Total: 3}},
				{Granularity: "minute", Dimension: "client", BucketStart: 100, Entity: "client-a", Delta: MetricsDelta{Total: 8}},
				{Granularity: "hour", Dimension: "domain", BucketStart: 100, Entity: "client-a", Delta: MetricsDelta{Total: 7}},
			}))
			require.NoError(t, tx.Commit())
			require.NoError(t, ensureSchema(conn))
			for _, entity := range []string{"client-a", ""} {
				query, args := metricSeriesQuery(DimensionClient, GranularityHour, entity, 100, 200)
				plan := metricSeriesPlan(t.Context(), t, conn, query, args)
				if entity != "" {
					require.Contains(t, plan, "entity_id=? AND bucket_start>?")
					require.NotContains(t, plan, "TEMP B-TREE")
				} else {
					require.Contains(t, plan, "USING PRIMARY KEY")
				}
				rows, err := conn.QueryContext(t.Context(), query, args...)
				require.NoError(t, err)
				result, err := scanMetricRows(rows)
				require.NoError(t, err)
				if entity != "" {
					require.Len(t, result, 2)
					require.Equal(t, "client-a", result[0].Entity)
					require.Equal(t, uint64(1), result[0].Total)
					require.Equal(t, int64(200), result[1].BucketStart)
					require.Equal(t, uint64(2), result[1].Total)
				} else {
					require.Len(t, result, 3)
					require.Equal(t, "client-b", result[1].Entity)
					require.Equal(t, uint64(9), result[1].Total)
				}
			}
			var version int
			require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
			require.Equal(t, schemaVersion(), version)
		})
	}
}

func metricSeriesPlan(ctx context.Context, t *testing.T, conn *sql.DB, query string, args []any) string {
	t.Helper()
	rows, err := conn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan.WriteString(detail)
	}
	require.NoError(t, rows.Err())

	return plan.String()
}
