package querylog

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestLateFlushPreservesCurrentWindowMetrics(t *testing.T) {
	for _, days := range []int{7, 30} {
		t.Run(fmt.Sprintf("%d_days", days), func(t *testing.T) {
			require.NoError(t, storage.CloseDB())
			t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
			require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "late.db")))
			now := time.Now()
			expired := now.AddDate(0, 0, -days)
			batch, err := storage.NewBatch()
			require.NoError(t, err)
			defer storage.RollbackBatch(batch)
			for _, dimension := range []string{storage.DimensionDomain, storage.DimensionClient} {
				require.NoError(t, storage.UpsertMetrics(batch, []storage.MetricInput{{
					Dimension: dimension, Granularity: storage.GranularityDay,
					BucketStart: storage.DayBucket(expired), Entity: "late.test", EntityLabel: "late.test",
					Delta: storage.MetricsDelta{Total: 10, Blocked: 10, TotalLatencyMs: 20},
				}}))
			}
			require.NoError(t, storage.CommitBatch(batch))
			require.NoError(t, storage.MaintainWindowRollups(now.AddDate(0, 0, -1)))
			entries := make([]*storage.QueryLogEntry, 1, 6)
			entries[0] = &storage.QueryLogEntry{
				Timestamp: expired.UnixMilli(), Domain: "late.test",
				ClientName: "late.test", ResponseType: "BLOCKED", DurationMs: 2,
			}
			for range 5 {
				entries = append(entries, &storage.QueryLogEntry{
					Timestamp: now.UnixMilli(), Domain: "late.test",
					ClientName: "late.test", ResponseType: "BLOCKED", DurationMs: 2,
				})
			}
			w := &AsyncLogWriter{}
			require.NoError(t, w.flushContext(t.Context(), entries, newAggregationMaps()))
			require.NoError(t, storage.MaintainWindowRollups(now))
			for _, spec := range storage.WindowSpecs() {
				want := uint64(5)
				if days == 7 && spec.Days == 30 {
					want = 16
				}
				for _, dimension := range []string{storage.DimensionDomain, storage.DimensionClient} {
					rows, err := storage.GetMetricSeries(dimension, spec.Granularity, "late.test", 0, 0)
					require.NoError(t, err)
					require.Len(t, rows, 1)
					require.Equal(t, want, rows[0].Total)
					require.Equal(t, want, rows[0].Blocked)
					require.Equal(t, want*2, rows[0].TotalLatency)
				}
			}
		})
	}
}
