package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestDashboardTopFailedRefreshStopsServingStale(t *testing.T) {
	for _, tc := range []struct {
		dimension string
		handler   http.HandlerFunc
	}{
		{storage.DimensionDomain, handleTopDomains},
		{storage.DimensionClient, handleTopClients},
	} {
		t.Run(tc.dimension, func(t *testing.T) {
			require.NoError(t, storage.CloseDB())
			path := filepath.Join(t.TempDir(), "failed-refresh.db")
			require.NoError(t, storage.InitDB(path))
			invalidateDashboardCache()
			t.Cleanup(func() {
				require.NoError(t, storage.CloseDB())
				invalidateDashboardCache()
			})
			request := func() *httptest.ResponseRecorder {
				response := httptest.NewRecorder()
				tc.handler(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?range=1h", nil))

				return response
			}
			waitForRefresh := func() {
				dashboardCache.mu.Lock()
				done := dashboardCache.building[tc.dimension+":"+windowOneHour]
				dashboardCache.mu.Unlock()
				if done != nil {
					waitDashboardBuild(t, done)
				}
			}
			require.Equal(t, http.StatusOK, request().Code)
			dashboardCache.mu.Lock()
			dashboardCache.topCache(tc.dimension)[windowOneHour].Expires = time.Now().Add(-24 * time.Hour)
			dashboardCache.mu.Unlock()
			require.NoError(t, storage.CloseDB())

			stale := request()
			waitForRefresh()
			require.Equal(t, http.StatusOK, stale.Code, "an expired snapshot remains available while its refresh runs")
			for range 3 {
				failed := request()
				waitForRefresh()
				require.Equal(t, http.StatusInternalServerError, failed.Code, "a failed refresh must stop serving stale success responses")
			}

			require.NoError(t, storage.InitDB(path))
			require.Equal(t, http.StatusOK, request().Code, "a later successful build must recover the cache")
		})
	}
}

func TestDashboardTopFailedBuildPreservesNewGeneration(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	for _, dimension := range []string{storage.DimensionDomain, storage.DimensionClient} {
		t.Run(dimension, func(t *testing.T) {
			cache := &dashboardSnapshotCache{
				domains:    make(map[string]*topWindowSnapshot),
				clients:    make(map[string]*topWindowSnapshot),
				building:   make(map[string]chan struct{}),
				generation: 1,
			}
			fresh := &topWindowSnapshot{Total: 2, Expires: time.Now().Add(snapshotTTL)}
			cache.topCache(dimension)[windowOneHour] = fresh
			_, err := cache.buildTop(t.Context(), dimension, windowOneHour, cache.topCache(dimension), 0)
			require.Error(t, err)
			got, err := cache.getTop(t.Context(), dimension, windowOneHour)
			require.NoError(t, err)
			require.Same(t, fresh, got, "an older failed build must not evict a newer generation's snapshot")
		})
	}
}

func TestTopSnapshotReadsOneDatabaseSnapshot(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "snapshot.db")))
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	now := time.Now()
	bucket := storage.BucketStart(now, storage.GranularityMinute)
	write := func() error {
		batch, err := storage.NewBatch()
		if err != nil {
			return err
		}
		defer storage.RollbackBatch(batch)
		if err := storage.UpsertMetrics(batch, []storage.MetricInput{
			{
				Dimension: storage.DimensionGlobal, Granularity: storage.GranularityMinute, BucketStart: bucket,
				Delta: storage.MetricsDelta{Total: 1, Blocked: 1},
			},
			{
				Dimension: storage.DimensionDomain, Granularity: storage.GranularityMinute, BucketStart: bucket,
				Entity: "only.test", EntityLabel: "only.test", Delta: storage.MetricsDelta{Total: 1, Blocked: 1},
			},
		}); err != nil {
			return err
		}

		return storage.CommitBatch(batch)
	}
	require.NoError(t, write())
	stop, result := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				result <- nil

				return
			default:
			}
			if err := write(); err != nil {
				result <- err

				return
			}
		}
	}()
	defer func() { close(stop); require.NoError(t, <-result) }()
	for range 200 {
		snapshot, err := buildTopSnapshotAt(t.Context(), now, storage.DimensionDomain, windowOneHour)
		require.NoError(t, err)
		require.Len(t, snapshot.All, 1)
		require.Equal(t, snapshot.Total, snapshot.All[0].Count)
		require.InDelta(t, 100, snapshot.All[0].Percentage, 0.001)
	}
}

func TestTruncateTopEntities(t *testing.T) {
	t.Parallel()

	items := make([]topEntitySnapshot, topSnapshotCap*100)
	items[0] = topEntitySnapshot{Name: "first.example", Count: 10}
	items[topSnapshotCap-1] = topEntitySnapshot{Name: "last.example", Count: 1}

	got := truncateTopEntities(items)
	if len(got) != topSnapshotCap || cap(got) >= cap(items) {
		t.Fatalf("truncated len/cap = %d/%d, original cap = %d", len(got), cap(got), cap(items))
	}
	if got[0] != items[0] || got[topSnapshotCap-1] != items[topSnapshotCap-1] {
		t.Fatal("truncation changed the retained ranking")
	}
	got[0].Name = "changed.example"
	if items[0].Name != "first.example" {
		t.Fatal("truncated ranking still shares its source array")
	}
}

func TestTop24HourWindowMatchesTrendMinuteWindow(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "top-window.db")))
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	now := time.Date(2026, time.November, 29, 12, 35, 0, 0, time.UTC)
	chartStart := now.Truncate(10 * time.Minute).Add(-143 * 10 * time.Minute)
	inputs := make([]storage.MetricInput, 0, 16)
	for _, at := range []time.Time{chartStart.Add(-time.Minute), chartStart, chartStart.Add(19 * time.Minute), now} {
		for _, granularity := range []string{storage.GranularityMinute, storage.GranularityHour} {
			for _, dimension := range []string{storage.DimensionGlobal, storage.DimensionDomain} {
				entity := ""
				if dimension == storage.DimensionDomain {
					entity = "window.example"
				}
				inputs = append(inputs, storage.MetricInput{
					Dimension: dimension, Granularity: granularity,
					BucketStart: storage.BucketStart(at, granularity), Entity: entity, EntityLabel: entity,
					Delta: storage.MetricsDelta{Total: 1, Blocked: 1},
				})
			}
		}
	}
	batch, err := storage.NewBatch()
	require.NoError(t, err)
	defer storage.RollbackBatch(batch)
	require.NoError(t, storage.UpsertMetrics(batch, inputs))
	require.NoError(t, storage.CommitBatch(batch))
	granularity, start, end := topWindowBounds(now, window24Hours)
	require.Equal(t, storage.GranularityMinute, granularity)
	require.Equal(t, chartStart.Unix(), start)
	require.Equal(t, now.Truncate(time.Minute).Unix(), end)
	snapshot, err := buildTopSnapshotAt(t.Context(), now, storage.DimensionDomain, window24Hours)
	require.NoError(t, err)
	require.Equal(t, uint64(3), snapshot.Total)
	require.Len(t, snapshot.All, 1)
	require.Equal(t, uint64(3), snapshot.All[0].Count)
	require.InDelta(t, 100, snapshot.All[0].Percentage, 0.001)
}
