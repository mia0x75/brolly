package storage

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func BenchmarkRetentionCleanup(b *testing.B) {
	resetStorageState()
	b.Cleanup(resetStorageState)
	require.NoError(b, InitDB(filepath.Join(b.TempDir(), "cleanup.db")))
	now := time.Now()
	const count = 8192
	entries := make([]*QueryLogEntry, count)
	metrics := make([]MetricInput, count)
	for i := range entries {
		entries[i] = &QueryLogEntry{Timestamp: now.AddDate(0, -2, 0).UnixMilli(), Domain: "expired.test"}
		metrics[i] = MetricInput{
			Dimension: DimensionDomain, Granularity: GranularityMinute,
			BucketStart: now.AddDate(0, -2, 0).Unix() + int64(i), Entity: "expired.test", Delta: MetricsDelta{Total: 1},
		}
	}
	require.NoError(b, MaintainWindowRollups(now))
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		batch, err := NewBatch()
		require.NoError(b, err)
		require.NoError(b, BatchInsertQueryLogs(entries, batch))
		require.NoError(b, UpsertMetrics(batch, metrics))
		require.NoError(b, CommitBatch(batch))
		b.StartTimer()
		result, err := CleanUpContext(b.Context(), 1)
		require.NoError(b, err)
		require.Equal(b, count, result.QueryLogsDeleted)
		require.Equal(b, count, result.MetricsDeleted)
	}
}

func BenchmarkWindowRollupRestart(b *testing.B) {
	resetStorageState()
	b.Cleanup(resetStorageState)
	path := filepath.Join(b.TempDir(), "restart.db")
	require.NoError(b, InitDB(path))
	now := time.Now()
	metrics := make([]MetricInput, 0, 500*30)
	for day := range 30 {
		for entity := range 500 {
			metrics = append(metrics, MetricInput{
				Dimension: DimensionDomain, Granularity: GranularityDay,
				BucketStart: DayBucket(now.AddDate(0, 0, -day)), Entity: fmt.Sprintf("domain-%d.test", entity),
				Delta: MetricsDelta{Total: 3, Blocked: 1},
			})
		}
	}
	batch, err := NewBatch()
	require.NoError(b, err)
	require.NoError(b, UpsertMetrics(batch, metrics))
	require.NoError(b, CommitBatch(batch))
	require.NoError(b, MaintainWindowRollups(now))
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		require.NoError(b, CloseDB())
		require.NoError(b, InitDB(path))
		b.StartTimer()
		require.NoError(b, MaintainWindowRollups(now))
	}
}

func BenchmarkMetricBatchWithWindowDeltas(b *testing.B) {
	resetStorageState()
	b.Cleanup(resetStorageState)
	require.NoError(b, InitDB(filepath.Join(b.TempDir(), "writer.db")))
	now := time.Now()
	require.NoError(b, MaintainWindowRollups(now))
	inputs := make([]MetricInput, 0, 300)
	for entity := range 100 {
		for _, granularity := range []string{GranularityDay, GranularityWindow7d, GranularityWindow30d} {
			bucket := int64(0)
			if granularity == GranularityDay {
				bucket = DayBucket(now)
			}
			inputs = append(inputs, MetricInput{
				Dimension: DimensionDomain, Granularity: granularity, BucketStart: bucket,
				Entity: fmt.Sprintf("writer-%d.test", entity), Delta: MetricsDelta{Total: 3, Blocked: 1},
			})
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		batch, err := NewBatch()
		require.NoError(b, err)
		require.NoError(b, UpsertMetrics(batch, inputs))
		require.NoError(b, CommitBatch(batch))
	}
}
