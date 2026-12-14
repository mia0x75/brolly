package storage

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCleanupAdvancesDelayedWindowBeforeDeletingBuckets(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "cleanup.db")))
	now := time.Now()
	earlier := now.AddDate(0, 0, -5)
	expired := WindowStart(earlier, 30)
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	for _, dimension := range []string{DimensionDomain, DimensionClient} {
		require.NoError(t, UpsertMetrics(batch, []MetricInput{
			{
				Dimension: dimension, Granularity: GranularityDay, BucketStart: expired,
				Entity: "expired.test", EntityLabel: "expired.test", Delta: MetricsDelta{Total: 10},
			},
		}))
	}
	require.NoError(t, CommitBatch(batch))
	require.NoError(t, MaintainWindowRollups(earlier))
	_, err = CleanUpContext(t.Context(), 1)
	require.NoError(t, err)
	require.NoError(t, MaintainWindowRollups(now))
	for _, dimension := range []string{DimensionDomain, DimensionClient} {
		rows, err := GetTopEntities(dimension, GranularityWindow30d, 0, 0)
		require.NoError(t, err)
		require.Empty(t, rows)
	}
}

func TestCleanupDeletesRawHistoryWhenRollupMaintenanceFails(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "failed-rollups.db")))
	now := time.Now()
	earlier := now.AddDate(0, 0, -5)
	expired := WindowStart(earlier, 30)
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	for _, dimension := range []string{DimensionDomain, DimensionClient} {
		require.NoError(t, UpsertMetrics(batch, []MetricInput{{
			Dimension: dimension, Granularity: GranularityDay, BucketStart: expired,
			Entity: "expired.test", EntityLabel: "expired.test", Delta: MetricsDelta{Total: 10},
		}}))
	}
	require.NoError(t, CommitBatch(batch))
	require.NoError(t, MaintainWindowRollups(earlier))
	conn, err := getDB()
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER fail_cleanup_rollup BEFORE INSERT ON metrics
WHEN NEW.kind_id IN (SELECT id FROM kinds WHERE dimension='meta') BEGIN SELECT RAISE(ABORT, 'rollup unavailable'); END`)
	require.NoError(t, err)
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{
		{Timestamp: now.AddDate(0, -2, 0).UnixMilli(), Domain: "expired.test"},
		{Timestamp: now.UnixMilli(), Domain: "recent.test"},
		{Timestamp: now.UnixMilli(), Domain: "canary.test"},
	}))
	_, err = conn.ExecContext(t.Context(), "DELETE FROM query_logs WHERE domain_id = (SELECT id FROM entities WHERE value = ?)", "canary.test")
	require.NoError(t, err)

	result, err := CleanUpContext(t.Context(), 1)
	require.ErrorContains(t, err, "rollup unavailable")
	require.Equal(t, 1, result.QueryLogsDeleted)
	require.Zero(t, result.MetricsDeleted)
	page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, "recent.test", page.Entries[0].Domain)
	for _, dimension := range []string{DimensionDomain, DimensionClient} {
		rows, err := GetMetricSeries(dimension, GranularityDay, "expired.test", expired, expired)
		require.NoError(t, err)
		require.Len(t, rows, 1)
	}
	_, err = conn.ExecContext(t.Context(), "DROP TRIGGER fail_cleanup_rollup")
	require.NoError(t, err)
	require.NoError(t, MaintainWindowRollups(now))
	for _, dimension := range []string{DimensionDomain, DimensionClient} {
		rows, err := GetTopEntities(dimension, GranularityWindow30d, 0, 0)
		require.NoError(t, err)
		require.Empty(t, rows)
	}
}

func TestCleanupReportsCommittedRawDeletesWhenMetricCleanupFails(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "failed-metrics.db")))
	now := time.Now()
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{
		Timestamp: now.AddDate(0, -2, 0).UnixMilli(), Domain: "expired.test",
	}}))
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	require.NoError(t, UpsertMetrics(batch, []MetricInput{{
		Dimension: DimensionGlobal, Granularity: GranularityMinute,
		BucketStart: now.AddDate(0, -2, 0).Unix(), Delta: MetricsDelta{Total: 1},
	}, {
		Dimension: DimensionDomain, Granularity: GranularityMinute,
		BucketStart: now.AddDate(0, -2, 0).Unix(), Entity: "expired.test", Delta: MetricsDelta{Total: 1},
	}}))
	require.NoError(t, CommitBatch(batch))
	conn, err := getDB()
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER fail_metric_cleanup BEFORE DELETE ON metrics
WHEN OLD.kind_id = (SELECT id FROM kinds WHERE granularity = 'minute' AND dimension = 'domain')
BEGIN SELECT RAISE(ABORT, 'metric cleanup unavailable'); END`)
	require.NoError(t, err)

	result, err := CleanUpContext(t.Context(), 1)
	require.ErrorContains(t, err, "metric cleanup unavailable")
	require.Equal(t, 1, result.QueryLogsDeleted)
	require.Equal(t, 1, result.MetricsDeleted)
	page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Empty(t, page.Entries)
}

func TestCleanupRemovesEpochAndMinimumMetricBuckets(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "epoch.db")))
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	for _, bucket := range []int64{0, math.MinInt64} {
		for _, granularity := range []string{GranularityMinute, GranularityHour, GranularityDay, GranularityAllTime} {
			for _, dimension := range cleanupDimensions() {
				require.NoError(t, UpsertMetrics(batch, []MetricInput{{
					Dimension: dimension, Granularity: granularity, BucketStart: bucket, Delta: MetricsDelta{Total: 1},
				}}))
			}
		}
	}
	require.NoError(t, CommitBatch(batch))
	result, err := CleanUpContext(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, 22, result.MetricsDeleted)
	for _, bucket := range []int64{0, math.MinInt64} {
		rows, err := GetMetricSeries(DimensionGlobal, GranularityDay, "", bucket, bucket)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		rows, err = GetMetricSeries(DimensionGlobal, GranularityAllTime, "", bucket, bucket)
		require.NoError(t, err)
		require.Len(t, rows, 1)
	}
}
