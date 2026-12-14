package storage

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func seedWindowSnapshot(t *testing.T, now time.Time, days int, dimension string) MetricRange {
	t.Helper()
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "snapshot.db")))
	source := MetricRange{Granularity: GranularityDay, Start: WindowStart(now, days), End: DayBucket(now), Rollup: GranularityWindow7d}
	if days == 30 {
		source.Rollup = GranularityWindow30d
	}
	batch, err := NewBatchContext(t.Context())
	require.NoError(t, err)
	defer RollbackBatch(batch)
	for _, entry := range []struct {
		bucket int64
		count  uint64
	}{{source.Start, 10}, {source.End, 5}} {
		require.NoError(t, UpsertMetrics(batch, []MetricInput{
			{
				Dimension: dimension, Granularity: GranularityDay, BucketStart: entry.bucket,
				Entity: "only.example", EntityLabel: "only.example", Delta: MetricsDelta{Total: entry.count, Blocked: entry.count},
			},
			{
				Dimension: DimensionGlobal, Granularity: GranularityDay, BucketStart: entry.bucket,
				Delta: MetricsDelta{Total: entry.count, Blocked: entry.count},
			},
		}))
	}
	require.NoError(t, CommitBatch(batch))
	require.NoError(t, MaintainWindowRollupsContext(t.Context(), now))

	return source
}

func TestMetricSnapshotRequiresCompleteCoverage(t *testing.T) {
	for _, days := range []int{7, 30} {
		for _, dimension := range []string{DimensionDomain, DimensionClient} {
			t.Run(fmt.Sprintf("%dd/%s", days, dimension), func(t *testing.T) {
				now := time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)
				source := seedWindowSnapshot(t, now, days, dimension)
				db, err := getDB()
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), `UPDATE metrics SET total = 99, blocked = 99
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?) AND entity_id = (SELECT id FROM entities WHERE value = ?)`, source.Rollup, dimension, "only.example")
				require.NoError(t, err)
				for _, state := range []struct {
					name       string
					start, end int64
					complete   int
					want       uint64
				}{
					{"complete", source.Start, source.End, 1, 99},
					{"wrong start", source.Start - 1, source.End, 1, 15},
					{"wrong end", source.Start, source.End - 1, 1, 15},
					{"incomplete", source.Start, source.End, 0, 15},
				} {
					t.Run(state.name, func(t *testing.T) {
						_, err := db.ExecContext(t.Context(), `UPDATE metrics SET total = ?, blocked = ?, other = ?
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?) AND entity_id = (SELECT id FROM entities WHERE value = ?)`, state.start, state.end, state.complete,
							granularityWindowState, dimensionMeta, source.Rollup)
						require.NoError(t, err)
						entities, global, err := GetTopEntitiesWithTotals(t.Context(), dimension, source, source)
						require.NoError(t, err)
						require.Equal(t, []EntityMetric{{Entity: "only.example", Label: "only.example", Total: state.want, Blocked: state.want}}, entities)
						require.EqualValues(t, 15, global.Total)
						suggestions, err := GetEntitySuggestions(t.Context(), dimension, source, "ONLY", 10)
						require.NoError(t, err)
						require.Equal(t, entities, suggestions)
					})
				}
			})
		}
	}
}

type snapshotMax struct {
	pause func()
	value string
}

func (m *snapshotMax) Step(value string) {
	m.pause()
	m.value = max(m.value, value)
}

func (m *snapshotMax) Done() string { return m.value }

func TestMetricSnapshotAllowsConcurrentWindowMaintenance(t *testing.T) {
	for _, days := range []int{7, 30} {
		for _, dimension := range []string{DimensionDomain, DimensionClient} {
			t.Run(fmt.Sprintf("%dd/%s", days, dimension), func(t *testing.T) {
				now := time.Date(2026, time.December, 4, 23, 59, 59, 0, time.UTC)
				source := seedWindowSnapshot(t, now, days, dimension)
				db, err := getDB()
				require.NoError(t, err)
				db.SetMaxIdleConns(1)
				reader, err := db.Conn(t.Context())
				require.NoError(t, err)
				entered, release := make(chan struct{}), make(chan struct{})
				var pauseOnce, releaseOnce sync.Once
				unblock := func() { releaseOnce.Do(func() { close(release) }) }
				defer unblock()
				require.NoError(t, reader.Raw(func(driverConn any) error {
					conn, ok := driverConn.(*sqlite3.SQLiteConn)
					if !ok {
						return fmt.Errorf("unexpected driver %T", driverConn)
					}

					return conn.RegisterAggregator("max", func() *snapshotMax {
						return &snapshotMax{pause: func() { pauseOnce.Do(func() { close(entered); <-release }) }}
					}, true)
				}))
				require.NoError(t, reader.Close())
				type result struct {
					entities []EntityMetric
					global   GlobalStats
					err      error
				}
				done := make(chan result, 1)
				go func() {
					entities, global, err := GetTopEntitiesWithTotals(t.Context(), dimension, source, source)
					done <- result{entities, global, err}
				}()
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("read did not reach its snapshot barrier")
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				require.NoError(t, MaintainWindowRollupsContext(ctx, now.Add(2*time.Second)), "maintenance must commit before the read resumes")
				unblock()
				got := <-done
				require.NoError(t, got.err)
				require.EqualValues(t, 15, got.global.Total)
				require.EqualValues(t, 15, got.entities[0].Total)
				source.Start, source.End = WindowStart(now.Add(2*time.Second), days), DayBucket(now.Add(2*time.Second))
				entities, global, err := GetTopEntitiesWithTotals(t.Context(), dimension, source, source)
				require.NoError(t, err)
				require.EqualValues(t, 5, entities[0].Total)
				require.EqualValues(t, 5, global.Total)
			})
		}
	}
}
