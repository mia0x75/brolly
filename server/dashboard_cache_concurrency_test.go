package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestWindowReadsDoNotWaitForLogWriter(t *testing.T) {
	for _, dimension := range []string{storage.DimensionDomain, storage.DimensionClient} {
		for _, window := range []struct {
			name string
			days int
		}{{window7Days, 7}, {window30Days, 30}} {
			t.Run(dimension+"/"+window.name, func(t *testing.T) {
				require.NoError(t, storage.CloseDB())
				require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "reader-writer.db")))
				defer func() { require.NoError(t, storage.CloseDB()) }()
				now := time.Now()
				batch, err := storage.NewBatch()
				require.NoError(t, err)
				defer storage.RollbackBatch(batch)
				for _, bucket := range []struct {
					start int64
					total uint64
				}{{storage.WindowStart(now, window.days), 10}, {storage.DayBucket(now), 5}} {
					require.NoError(t, storage.UpsertMetrics(batch, []storage.MetricInput{
						{
							Dimension: dimension, Granularity: storage.GranularityDay, BucketStart: bucket.start,
							Entity: "only.example", EntityLabel: "only.example", Delta: storage.MetricsDelta{Total: bucket.total},
						},
						{
							Dimension: storage.DimensionGlobal, Granularity: storage.GranularityDay, BucketStart: bucket.start,
							Delta: storage.MetricsDelta{Total: bucket.total},
						},
					}))
				}
				require.NoError(t, storage.CommitBatch(batch))
				require.NoError(t, storage.MaintainWindowRollups(now))
				err = storage.WithWindowRollupUpdateContext(t.Context(), func() error {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					snapshot, readErr := buildTopSnapshotAt(ctx, now, dimension, window.name)
					require.NoError(t, readErr, "a ranking read must not acquire the writer semaphore")
					require.EqualValues(t, 15, snapshot.Total)
					require.Len(t, snapshot.All, 1)
					require.EqualValues(t, 15, snapshot.All[0].Count)
					items, readErr := searchEntitySuggestions(ctx, dimension, window.name, "only", 10)
					require.NoError(t, readErr, "search must not acquire the writer semaphore")
					require.Equal(t, []storage.EntityMetric{{Entity: "only.example", Label: "only.example", Total: 15}}, items)

					return nil
				})
				require.NoError(t, err)
			})
		}
	}
}
