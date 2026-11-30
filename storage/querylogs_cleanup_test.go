package storage

import (
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCleanupBatchBoundaries(t *testing.T) {
	for _, count := range []int{0, 1, 511, 512, 513, 1025} {
		t.Run(fmt.Sprintf("rows=%d", count), func(t *testing.T) {
			resetStorageState()
			t.Cleanup(resetStorageState)
			require.NoError(t, InitDB(filepath.Join(t.TempDir(), "boundary.db")))
			cutoff := time.Unix(10000, 0)
			entries := make([]*QueryLogEntry, count)
			inputs := make([]MetricInput, count)
			for i := range entries {
				entries[i] = &QueryLogEntry{Timestamp: cutoff.UnixMilli() - int64(i%3+1), Domain: "expired.test"}
				inputs[i] = MetricInput{
					Dimension: DimensionDomain, Granularity: GranularityMinute, BucketStart: cutoff.Unix() - 1,
					Entity: fmt.Sprintf("expired-%04d.test", i), Delta: MetricsDelta{Total: 1},
				}
			}
			require.NoError(t, BatchInsertQueryLogs(entries))
			batch, err := NewBatch()
			require.NoError(t, err)
			require.NoError(t, UpsertMetrics(batch, inputs))
			require.NoError(t, CommitBatch(batch))
			conn, err := getDB()
			require.NoError(t, err)
			var maxID int64
			require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT COALESCE(MAX(id), 0) FROM query_logs`).Scan(&maxID))
			// A later backdated insert can lie inside the deleted timestamp range.
			require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{
				{Timestamp: cutoff.UnixMilli() - 2, Domain: "backdated.test"},
				{Timestamp: cutoff.UnixMilli(), Domain: "retained.test"},
			}))
			rawCursor := queryLogCleanupCursor{timestamp: math.MinInt64}
			metricCursor := metricCleanupCursor{bucket: math.MinInt64}
			for remaining := count; ; remaining -= cleanupBatchSize {
				want := min(max(remaining, 0), cleanupBatchSize)
				require.NoError(t, withTxContext(t.Context(), func(tx *sql.Tx) error {
					deleted, err := deleteExpiredQueryLogs(t.Context(), tx, cutoff, maxID, &rawCursor)
					require.NoError(t, err)
					require.Equal(t, want, deleted)
					deleted, err = deleteMetricBuckets(t.Context(), tx, GranularityMinute, DimensionDomain,
						cutoff.Unix(), cleanupBatchSize, &metricCursor)
					require.NoError(t, err)
					require.Equal(t, want, deleted)

					return nil
				}))
				if remaining <= 0 {
					break
				}
			}
			var remaining int
			require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM query_logs`).Scan(&remaining))
			require.Equal(t, 2, remaining)
			require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM metrics`).Scan(&remaining))
			require.Zero(t, remaining)
		})
	}
}
