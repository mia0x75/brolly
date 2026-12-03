package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestShortWindowReadsDoNotWaitForRollupMaintenance(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "short-window.db")))
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	now := time.Now()
	batch, err := storage.NewBatch()
	require.NoError(t, err)
	defer storage.RollbackBatch(batch)
	for _, dimension := range []string{storage.DimensionGlobal, storage.DimensionDomain, storage.DimensionClient} {
		entity := "host.example"
		if dimension == storage.DimensionGlobal {
			entity = ""
		}
		require.NoError(t, storage.UpsertMetrics(batch, []storage.MetricInput{{
			Dimension: dimension, Granularity: storage.GranularityMinute,
			BucketStart: storage.BucketStart(now, storage.GranularityMinute), Entity: entity, EntityLabel: entity,
			Delta: storage.MetricsDelta{Total: 3, Blocked: 1},
		}}))
	}
	require.NoError(t, storage.CommitBatch(batch))
	err = storage.WithWindowRollupUpdateContext(t.Context(), func() error {
		for _, window := range []string{windowOneHour, window24Hours} {
			for _, dimension := range []string{storage.DimensionDomain, storage.DimensionClient} {
				for _, operation := range []string{"top", "suggestions"} {
					t.Run(window+"/"+dimension+"/"+operation, func(t *testing.T) {
						ctx, cancel := context.WithTimeout(t.Context(), time.Second)
						defer cancel()
						if operation == "top" {
							snapshot, err := buildTopSnapshotAt(ctx, now, dimension, window)
							require.NoError(t, err)
							require.EqualValues(t, 3, snapshot.Total)
							require.EqualValues(t, 1, snapshot.BlockedTotal)
							require.Len(t, snapshot.All, 1)
							require.Equal(t, "host.example", snapshot.All[0].Name)
							require.EqualValues(t, 3, snapshot.All[0].Count)
						} else {
							entities, err := searchEntitySuggestions(ctx, dimension, window, "host", 10)
							require.NoError(t, err)
							require.Len(t, entities, 1)
							require.Equal(t, "host.example", entities[0].Entity)
							require.EqualValues(t, 3, entities[0].Total)
						}
					})
				}
			}
		}

		return nil
	})
	require.NoError(t, err)
}
