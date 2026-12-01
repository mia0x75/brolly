package server

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestTopSourceSelectionWaitsForWindowMaintenance(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	path := filepath.Join(t.TempDir(), "window-snapshot.db")
	require.NoError(t, storage.InitDB(path))
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	now := time.Date(2026, time.December, 1, 23, 59, 59, 0, time.UTC)
	batch, err := storage.NewBatch()
	require.NoError(t, err)
	defer storage.RollbackBatch(batch)
	for _, day := range []int64{storage.WindowStart(now, 7), storage.DayBucket(now)} {
		for _, dimension := range []string{storage.DimensionGlobal, storage.DimensionDomain} {
			entity := ""
			if dimension == storage.DimensionDomain {
				entity = "only.example"
			}
			require.NoError(t, storage.UpsertMetrics(batch, []storage.MetricInput{{
				Dimension: dimension, Granularity: storage.GranularityDay, BucketStart: day,
				Entity: entity, EntityLabel: entity, Delta: storage.MetricsDelta{Total: 10, Blocked: 10},
			}}))
		}
	}
	require.NoError(t, storage.CommitBatch(batch))
	require.NoError(t, storage.MaintainWindowRollups(now))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	locked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	maintenance := make(chan error, 1)
	go func() {
		maintenance <- storage.WithWindowRollupUpdateContext(t.Context(), func() error {
			close(locked)
			<-release
			_, updateErr := db.ExecContext(t.Context(), "UPDATE metrics SET total = ? WHERE granularity = ? AND dimension = ?",
				10, storage.GranularityWindow7d, storage.DimensionDomain)
			if updateErr != nil {
				return updateErr
			}
			_, updateErr = db.ExecContext(t.Context(), "UPDATE metrics SET total = ? WHERE granularity = ? AND dimension = ? AND entity = ?",
				storage.WindowStart(now.Add(2*time.Second), 7), "window_state", "meta", storage.GranularityWindow7d)

			return updateErr
		})
	}()
	defer func() { unblock(); require.NoError(t, <-maintenance) }()
	<-locked
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err = buildTopSnapshotAt(ctx, now, storage.DimensionDomain, window7Days)
	require.ErrorIs(t, err, context.DeadlineExceeded, "waiting for maintenance must honor the caller deadline")
	type result struct {
		snapshot *topWindowSnapshot
		err      error
	}
	finished := make(chan result, 1)
	go func() {
		snapshot, buildErr := buildTopSnapshotAt(t.Context(), now, storage.DimensionDomain, window7Days)
		finished <- result{snapshot, buildErr}
	}()
	select {
	case <-finished:
		t.Fatal("Top source selection passed active window maintenance")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	select {
	case got := <-finished:
		require.NoError(t, got.err)
		require.EqualValues(t, 20, got.snapshot.Total)
		require.Len(t, got.snapshot.All, 1)
		require.EqualValues(t, 20, got.snapshot.All[0].Count)
		require.InDelta(t, 100, got.snapshot.All[0].Percentage, 0.001)
	case <-time.After(time.Second):
		t.Fatal("Top read did not finish after maintenance")
	}
}
