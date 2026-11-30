package storage

import (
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
			{Dimension: dimension, Granularity: GranularityDay, BucketStart: expired,
				Entity: "expired.test", EntityLabel: "expired.test", Delta: MetricsDelta{Total: 10}},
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
