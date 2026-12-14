package server

import (
	"database/sql"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestDashboardSummaryConcurrentReadsDoNotRegress(t *testing.T) {
	db, started, release := blockingDashboardMetrics(t)
	type result struct {
		stats storage.GlobalStats
		err   error
	}
	old := make(chan result, 1)
	go func() {
		stats, err := dashboardCache.getSummary(t.Context())
		old <- result{stats, err}
	}()
	waitDashboardBuild(t, started)
	_, err := db.ExecContext(t.Context(), "UPDATE metrics_source SET total = ?, blocked = ? WHERE total = ?", 2, 1, 1)
	require.NoError(t, err)
	fresh, err := dashboardCache.getSummary(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(2), fresh.Total)
	release()
	select {
	case got := <-old:
		require.NoError(t, got.err)
		require.Equal(t, fresh, got.stats, "an older caller must use the newer snapshot already published")
	case <-time.After(5 * time.Second):
		t.Fatal("older summary read did not finish")
	}
	cached, err := dashboardCache.getSummary(t.Context())
	require.NoError(t, err)
	require.Equal(t, fresh, cached, "an older cold read must not replace the already published counters")
}

func TestDashboardSummaryInvalidationDuringBuild(t *testing.T) {
	db, started, release := blockingDashboardMetrics(t)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = dashboardCache.getSummary(t.Context())
	}()
	waitDashboardBuild(t, started)
	invalidateDashboardCache()
	_, err := db.ExecContext(t.Context(), "UPDATE metrics_source SET total = ? WHERE total = ?", 2, 1)
	require.NoError(t, err)
	stats, err := dashboardCache.getSummary(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(2), stats.Total)
	release()
	waitDashboardBuild(t, finished)
	stats, err = dashboardCache.getSummary(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(2), stats.Total, "an old summary must not replace the refreshed summary")
}

func TestDashboardTopInvalidationDuringBuild(t *testing.T) {
	for _, dimension := range []string{storage.DimensionDomain, storage.DimensionClient} {
		for _, warm := range []bool{false, true} {
			name := dimension + "/cold"
			if warm {
				name = dimension + "/stale"
			}
			t.Run(name, func(t *testing.T) {
				testDashboardTopInvalidation(t, dimension, warm)
			})
		}
	}
}

func testDashboardTopInvalidation(t *testing.T, dimension string, warm bool) {
	t.Helper()
	db, started, release := blockingDashboardMetrics(t)
	oldFinished := make(chan struct{})
	if warm {
		stale := &topWindowSnapshot{Total: 1, Expires: time.Now().Add(-time.Second)}
		dashboardCache.topCache(dimension)[windowOneHour] = stale
		got, err := dashboardCache.getTop(t.Context(), dimension, windowOneHour)
		require.NoError(t, err)
		require.Same(t, stale, got)
	} else {
		go func() {
			defer close(oldFinished)
			_, _ = dashboardCache.getTop(t.Context(), dimension, windowOneHour)
		}()
	}
	waitDashboardBuild(t, started)
	if warm {
		snapshot, err := dashboardCache.getTop(t.Context(), dimension, windowOneHour)
		require.NoError(t, err)
		require.Equal(t, uint64(1), snapshot.Total)
	}
	dashboardCache.mu.Lock()
	done := dashboardCache.building[dimension+":"+windowOneHour]
	dashboardCache.mu.Unlock()
	require.NotNil(t, done)
	invalidateDashboardCache()
	_, err := db.ExecContext(t.Context(), "UPDATE metrics_source SET total = ? WHERE total = ?", 2, 1)
	require.NoError(t, err)
	type result struct {
		snapshot *topWindowSnapshot
		err      error
	}
	fresh := make(chan result, 1)
	go func() {
		snapshot, buildErr := dashboardCache.getTop(t.Context(), dimension, windowOneHour)
		fresh <- result{snapshot, buildErr}
	}()
	release()
	waitDashboardBuild(t, done)
	if !warm {
		waitDashboardBuild(t, oldFinished)
	}
	select {
	case got := <-fresh:
		require.NoError(t, got.err)
		require.Equal(t, uint64(2), got.snapshot.Total, "a request after invalidation must build fresh totals")
		require.Len(t, got.snapshot.All, 1)
		require.Equal(t, uint64(2), got.snapshot.All[0].Total)
	case <-time.After(5 * time.Second):
		t.Fatal("fresh top request did not finish")
	}
	snapshot, err := dashboardCache.getTop(t.Context(), dimension, windowOneHour)
	require.NoError(t, err)
	require.Equal(t, uint64(2), snapshot.Total)
}

func TestDashboardFinishBuildKeepsNewMarker(t *testing.T) {
	const key = "domain:1h"
	old, current := make(chan struct{}), make(chan struct{})
	cache := &dashboardSnapshotCache{building: map[string]chan struct{}{key: current}}
	cache.finishBuild(key, old)
	require.Equal(t, current, cache.building[key], "an old build must not remove a newer build's marker")
	select {
	case <-old:
	default:
		t.Fatal("old build did not wake its waiters")
	}
	cache.finishBuild(key, current)
	require.Empty(t, cache.building)
}

func blockingDashboardMetrics(t *testing.T) (*sql.DB, <-chan struct{}, func()) {
	t.Helper()
	require.NoError(t, storage.CloseDB())
	path := filepath.Join(t.TempDir(), "generation.db")
	require.NoError(t, storage.InitDB(path))
	require.NoError(t, storage.CloseDB())
	invalidateDashboardCache()
	probe, err := sql.Open("brolly-sqlite3", ":memory:")
	require.NoError(t, err)
	driver := probe.Driver().(*sqlite3.SQLiteDriver)
	require.NoError(t, probe.Close())
	previousHook := driver.ConnectHook
	started, resume := make(chan struct{}), make(chan struct{})
	var blocked atomic.Bool
	var unblock sync.Once
	release := func() { unblock.Do(func() { close(resume) }) }
	driver.ConnectHook = func(conn *sqlite3.SQLiteConn) error {
		if err := previousHook(conn); err != nil {
			return err
		}

		return conn.RegisterFunc("dashboard_block", func(total int64) int64 {
			if blocked.CompareAndSwap(false, true) {
				close(started)
				<-resume
			}

			return total
		}, false)
	}
	t.Cleanup(func() {
		release()
		require.NoError(t, storage.CloseDB())
		driver.ConnectHook = previousHook
		invalidateDashboardCache()
	})
	require.NoError(t, storage.InitDB(path))
	db, err := sql.Open("brolly-sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "ALTER TABLE metrics RENAME TO metrics_source")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE VIEW metrics AS SELECT
		kind_id, bucket_start, entity_id, entity_label_id, dashboard_block(total) AS total,
		blocked, cached, forwarded, filtered, local, other, dropped, errors, total_latency_ms, updated_at
		FROM metrics_source`)
	require.NoError(t, err)
	for _, row := range []struct {
		granularity string
		dimension   string
		bucket      int64
		entity      string
	}{
		{storage.GranularityAllTime, storage.DimensionGlobal, 0, ""},
		{storage.GranularityMinute, storage.DimensionGlobal, time.Now().Truncate(time.Minute).Unix(), ""},
		{storage.GranularityMinute, storage.DimensionDomain, time.Now().Truncate(time.Minute).Unix(), "example.test"},
		{storage.GranularityMinute, storage.DimensionClient, time.Now().Truncate(time.Minute).Unix(), "MOCK_CLIENT"},
	} {
		_, err = db.ExecContext(t.Context(), `INSERT OR IGNORE INTO kinds(granularity,dimension) VALUES(?,?);
			INSERT OR IGNORE INTO entities(value) VALUES(?);
			INSERT INTO metrics_source(kind_id,bucket_start,entity_id,total)
			VALUES((SELECT id FROM kinds WHERE granularity=? AND dimension=?),?,(SELECT id FROM entities WHERE value=?),1)`,
			row.granularity, row.dimension, row.entity, row.granularity, row.dimension, row.bucket, row.entity)
		require.NoError(t, err)
	}

	return db, started, release
}

func waitDashboardBuild(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dashboard build did not reach the expected checkpoint")
	}
}
