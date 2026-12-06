package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

// dashboardFixture records the metric buckets used by the dashboard tests.
type dashboardFixture struct {
	minuteBucket int64
	hourBucket   int64
	dayBucket    int64
	oldHour      int64
	oldDay       int64
}

// TestDashboardMetricsHandlers covers the metrics-backed dashboard endpoints:
// exact and independently ranked Top 50 lists, chart densities, client
// filtering, snapshot refresh and the retention cleanup.
//
// The storage layer opens the embedded database only once per process, so the
// whole test shares a single database and runs its subtests in order.
func TestDashboardMetricsHandlers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dashboard.db")

	if err := storage.InitDB(dbPath); err != nil {
		t.Fatalf("storage.InitDB: %v", err)
	}

	fixture := seedDashboardMetrics(t)
	invalidateDashboardCache()
	t.Run("query logs honor request cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/logs/query", nil)
		rec := httptest.NewRecorder()
		handleQueryLogs(rec, req)
		if rec.Body.Len() != 0 {
			t.Fatalf("canceled query wrote a response: %s", rec.Body.String())
		}
	})

	t.Run("summary is backed by the all-time metric", func(t *testing.T) {
		testDashboardSummary(t, fixture)
	})
	t.Run("top domains are ranked exactly and capped at 50", func(t *testing.T) {
		testDashboardTopDomains(t, fixture)
	})
	t.Run("top domains blocked ranking is independent", func(t *testing.T) {
		testDashboardTopDomainsBlocked(t, fixture)
	})
	t.Run("top clients are ranked from the client metric", func(t *testing.T) {
		testDashboardTopClients(t, fixture)
	})
	t.Run("chart densities match the requested range", func(t *testing.T) {
		testDashboardChartDensities(t, fixture)
	})
	t.Run("charts can be filtered by client", func(t *testing.T) {
		testDashboardChartClientFilter(t, fixture)
	})
	t.Run("30d charts aggregate hourly rows without losing counts", func(t *testing.T) {
		testDashboardChartFourHourBuckets(t, fixture)
	})
	t.Run("query type breakdown uses the day metric", func(t *testing.T) {
		testDashboardQueryTypes(t, fixture)
	})
	t.Run("domain search matches the metric entities", func(t *testing.T) {
		testDashboardDomainSearch(t, fixture)
	})
	t.Run("refresh invalidates the cached snapshots", func(t *testing.T) {
		testDashboardRefresh(t, fixture)
	})
	// Cleanup now initializes the windows, so seed the initial rollup first.
	t.Run("top lists are served from the window rollups", func(t *testing.T) {
		testDashboardWindowRollups(t, fixture)
	})
	t.Run("cleanup only removes expired history", func(t *testing.T) {
		testDashboardCleanupInvalid(t)
		testDashboardCleanup(t, fixture)
	})
	t.Run("cleanup rejects an out-of-range window", func(t *testing.T) {
		testDashboardCleanupRange(t, fixture)
	})
	t.Run("stale window rollups fall back to the day buckets", func(t *testing.T) {
		testDashboardStaleWindowRollups(t, fixture)
	})
	t.Run("failed maintenance falls back after successful writes", func(t *testing.T) {
		testDashboardFailedMaintenance(t, dbPath)
	})
}

func testDashboardCleanupInvalid(t *testing.T) {
	t.Helper()
	before, err := storage.GetQueryLogsPage(t.Context(), "", 100, "", "", "", "")
	require.NoError(t, err)
	require.NotEmpty(t, before.Entries)
	for _, query := range []string{"months=12%20", "months=", "months=no", "months=999999999999999999999", "months=0", "months=13", "months=1&months=12"} {
		t.Run(query, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/stats/cleanup?"+query, nil)
			rec := httptest.NewRecorder()
			handleCleanupHistory(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			after, err := storage.GetQueryLogsPage(t.Context(), "", 100, "", "", "", "")
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func testDashboardFailedMaintenance(t *testing.T, dbPath string) {
	t.Helper()
	now := time.Now()
	require.NoError(t, storage.MaintainWindowRollups(now))
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER fail_rollup_maintenance BEFORE INSERT ON metrics
WHEN NEW.kind_id IN (SELECT id FROM kinds WHERE dimension='meta') BEGIN SELECT RAISE(ABORT, 'maintenance failed'); END`)
	require.NoError(t, err)
	defer func() {
		_, err := conn.ExecContext(t.Context(), `DROP TRIGGER fail_rollup_maintenance`)
		require.NoError(t, err)
		require.NoError(t, storage.MaintainWindowRollups(now))
	}()
	require.ErrorContains(t, storage.MaintainWindowRollups(now.AddDate(0, 0, 1)), "maintenance failed")
	require.False(t, storage.WindowRollupsReady())
	require.True(t, storage.WindowRollupsCurrent(now))
	seedDayDomain(t, storage.DayBucket(now), "maintenance-failure.test", 2)
	for _, window := range []string{window7Days, window30Days} {
		t.Run(window, func(t *testing.T) {
			snapshot, err := buildTopSnapshotAt(t.Context(), now, storage.DimensionDomain, window)
			require.NoError(t, err)
			var count uint64
			for _, entity := range snapshot.All {
				if entity.Name == "maintenance-failure.test" {
					count = entity.Count
				}
			}
			require.Equal(t, uint64(2), count)
		})
	}
}

// testDashboardSummary covers the "summary is backed by the all-time metric" scenario.
func testDashboardSummary(t *testing.T, _ dashboardFixture) {
	t.Helper()

	var summary StatsSummaryResponse
	apiRequest(t, http.MethodGet, "/api/stats/summary", &summary)

	if summary.TotalQueries != 77 {
		t.Fatalf("totalQueries = %d, want 77", summary.TotalQueries)
	}

	if summary.BlockedCount != 8 {
		t.Fatalf("blocked = %d, want 8", summary.BlockedCount)
	}

	if want := float64(8) / float64(77) * 100; summary.BlockedPercentage != want {
		t.Fatalf("blockedPercentage = %v, want %v", summary.BlockedPercentage, want)
	}
}

// testDashboardTopDomains covers the "top domains are ranked exactly and capped at 50" scenario.
func testDashboardTopDomains(t *testing.T, _ dashboardFixture) {
	t.Helper()

	var all []TopDomainEntry
	rec := apiRequest(t, http.MethodGet, "/api/stats/top_domains?range=24h&limit=50", &all)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET top_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(all) != topSnapshotCap {
		t.Fatalf("got %d entries, want %d", len(all), topSnapshotCap)
	}

	// The ranking is exact: alpha.test (10) beats beta.test (5), which
	// beats gamma.test (1). The filler domains all tie at 1 and are
	// ordered by name.
	if all[0].Name != "alpha.test" || all[0].Count != 10 {
		t.Fatalf("all[0] = %+v, want alpha.test with count 10", all[0])
	}

	if all[1].Name != "beta.test" || all[1].Count != 5 {
		t.Fatalf("all[1] = %+v, want beta.test with count 5", all[1])
	}

	if all[2].Name != "gamma.test" || all[2].Count != 1 {
		t.Fatalf("all[2] = %+v, want gamma.test with count 1", all[2])
	}

	// Percentages use the complete window denominator (77), not the
	// ranked subset.
	if want := float64(10) / float64(77) * 100; all[0].Percentage != want {
		t.Fatalf("all[0].Percentage = %v, want %v", all[0].Percentage, want)
	}

	// zz-tail.test ranks outside of the Top 50 and must not appear.
	if containsTopName(all, "zz-tail.test") {
		t.Fatal("zz-tail.test must not be part of the Top 50 list")
	}
}

// testDashboardWindowRollups covers the "top lists are served from the window
// rollups" scenario: once the rollups are ready the 7d list reads them instead
// of the day buckets.
func testDashboardWindowRollups(t *testing.T, _ dashboardFixture) {
	t.Helper()

	now := time.Now()
	day := storage.DayBucket(now)

	seedDayDomain(t, day, "rollup-seeded.test", 4)

	if err := storage.MaintainWindowRollups(now); err != nil {
		t.Fatalf("MaintainWindowRollups: %v", err)
	}

	if !storage.WindowRollupsReady() {
		t.Fatal("window rollups are not ready after maintenance")
	}

	// Day-only writes invalidate the certificate, so reads must fall back until maintenance.
	seedDayDomain(t, day, "day-only.test", 9)

	invalidateDashboardCache()

	var all []TopDomainEntry

	rec := apiRequest(t, http.MethodGet, "/api/stats/top_domains?range=7d&limit=50", &all)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET top_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if !containsTopName(all, "rollup-seeded.test") {
		t.Fatalf("rollup entity missing from the 7d list: %+v", all)
	}

	if !containsTopName(all, "day-only.test") {
		t.Fatal("7d list used an incomplete window rollup")
	}

	var found []SearchDomainEntry

	rec = apiRequest(t, http.MethodGet, "/api/stats/search_domains?range=7d&query=rollup", &found)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET search_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(found) != 1 || found[0].Domain != "rollup-seeded.test" || found[0].Count != 4 {
		t.Fatalf("search_domains = %+v, want the rollup entity", found)
	}

	rec = apiRequest(t, http.MethodGet, "/api/stats/search_domains?range=7d&query=day-only", &found)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET search_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(found) != 1 || found[0].Domain != "day-only.test" || found[0].Count != 9 {
		t.Fatalf("search_domains used an incomplete window rollup: %+v", found)
	}
}

// testDashboardStaleWindowRollups covers the window right after midnight:
// maintenance has not advanced the rollup watermarks yet, so the dashboard must
// read the day buckets instead of the rollup that still contains the expired day.
func testDashboardStaleWindowRollups(t *testing.T, _ dashboardFixture) {
	t.Helper()

	now := time.Now()
	tomorrow := now.AddDate(0, 0, 1)

	if err := storage.MaintainWindowRollups(now); err != nil {
		t.Fatalf("MaintainWindowRollups: %v", err)
	}

	// A query written after the last maintenance only exists in the day
	// buckets, exactly like the first query after midnight.
	seedDayDomain(t, storage.DayBucket(tomorrow), "day-only.test", 9)

	for _, window := range []string{window7Days, window30Days} {
		snapshot, err := buildTopSnapshotAt(t.Context(), tomorrow, storage.DimensionDomain, window)
		if err != nil {
			t.Fatalf("buildTopSnapshotAt(%s): %v", window, err)
		}

		found := false

		for _, entry := range snapshot.All {
			found = found || entry.Name == "day-only.test"
		}

		if !found {
			t.Fatalf("%s read the stale window rollup instead of the day buckets", window)
		}

		if snapshot.Total != 77 {
			t.Fatalf("%s total = %d, want 77", window, snapshot.Total)
		}
	}
}

// seedDayDomain adds one domain/day bucket.
func seedDayDomain(t *testing.T, day int64, name string, total uint64) {
	t.Helper()

	batch, err := storage.NewBatch()
	if err != nil {
		t.Fatalf("storage.NewBatch: %v", err)
	}

	err = storage.UpsertMetrics(batch, []storage.MetricInput{{
		Dimension: storage.DimensionDomain, Granularity: storage.GranularityDay,
		BucketStart: day, Entity: name, EntityLabel: name,
		Delta: storage.MetricsDelta{Total: total},
	}})
	if err != nil {
		t.Fatalf("storage.UpsertMetrics: %v", err)
	}

	if err := storage.CommitBatch(batch); err != nil {
		t.Fatalf("storage.CommitBatch: %v", err)
	}
}

// testDashboardTopDomainsBlocked covers the "top domains blocked ranking is independent" scenario.
func testDashboardTopDomainsBlocked(t *testing.T, _ dashboardFixture) {
	t.Helper()

	var blocked []TopDomainEntry
	rec := apiRequest(t, http.MethodGet, "/api/stats/top_domains?range=24h&limit=50&blocked=true", &blocked)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET top_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(blocked) != 3 {
		t.Fatalf("got %d blocked entries, want 3: %+v", len(blocked), blocked)
	}

	// The blocked ranking counts blocked queries only, so beta.test (5
	// blocked) outranks alpha.test (2 blocked) even though alpha.test has
	// twice the total traffic.
	if blocked[0].Name != "beta.test" || blocked[0].Count != 5 {
		t.Fatalf("blocked[0] = %+v, want beta.test with count 5", blocked[0])
	}

	if blocked[1].Name != "alpha.test" || blocked[1].Count != 2 {
		t.Fatalf("blocked[1] = %+v, want alpha.test with count 2", blocked[1])
	}

	// The real total stays available next to the ranking count.
	if blocked[1].Total != 10 {
		t.Fatalf("blocked[1].Total = %d, want 10", blocked[1].Total)
	}

	if blocked[0].Total != 5 {
		t.Fatalf("blocked[0].Total = %d, want 5", blocked[0].Total)
	}

	// The blocked ranking is built from the complete source set, so an
	// entity outside of the Top 50 list is still ranked.
	if blocked[2].Name != "zz-tail.test" || blocked[2].Count != 1 {
		t.Fatalf("blocked[2] = %+v, want zz-tail.test with count 1", blocked[2])
	}

	// Blocked percentages use the global blocked denominator (8).
	if want := float64(5) / float64(8) * 100; blocked[0].Percentage != want {
		t.Fatalf("blocked[0].Percentage = %v, want %v", blocked[0].Percentage, want)
	}

	if want := float64(1) / float64(8) * 100; blocked[2].Percentage != want {
		t.Fatalf("blocked[2].Percentage = %v, want %v", blocked[2].Percentage, want)
	}
}

// testDashboardTopClients covers the "top clients are ranked from the client metric" scenario.
func testDashboardTopClients(t *testing.T, _ dashboardFixture) {
	t.Helper()

	var clients []TopClientEntry
	rec := apiRequest(t, http.MethodGet, "/api/stats/top_clients?range=24h&limit=50", &clients)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET top_clients returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(clients) != 2 {
		t.Fatalf("got %d clients, want 2: %+v", len(clients), clients)
	}

	if clients[0].Name != "client-alpha" || clients[0].Count != 4 || clients[0].Blocked != 1 {
		t.Fatalf("clients[0] = %+v, want client-alpha with 4/1", clients[0])
	}

	if clients[1].Name != "client-beta" || clients[1].Count != 2 {
		t.Fatalf("clients[1] = %+v, want client-beta with count 2", clients[1])
	}

	if want := float64(4) / float64(77) * 100; clients[0].Percentage != want {
		t.Fatalf("clients[0].Percentage = %v, want %v", clients[0].Percentage, want)
	}
}

// testDashboardChartDensities covers the "chart densities match the requested range" scenario.
func testDashboardChartDensities(t *testing.T, fixture dashboardFixture) {
	t.Helper()

	cases := []struct {
		window string
		points int
		total  uint64
		step   time.Duration
		bucket int64
	}{
		{window: "1h", points: 60, total: 77, step: time.Minute, bucket: fixture.minuteBucket},
		{window: "24h", points: 144, total: 77, step: 10 * time.Minute, bucket: fixture.minuteBucket},
		{window: "7d", points: 168, total: 77, step: time.Hour, bucket: fixture.hourBucket},
		{window: "30d", points: 180, total: 77, step: 4 * time.Hour, bucket: fixture.hourBucket},
	}

	for _, tc := range cases {
		var entries []TrendEntry
		rec := apiRequest(t, http.MethodGet, "/api/stats/hourly_trend?range="+tc.window, &entries)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET hourly_trend returned %d: %s", rec.Code, rec.Body.String())
		}

		if len(entries) != tc.points {
			t.Fatalf("%s returned %d points, want %d", tc.window, len(entries), tc.points)
		}
		wantBucket := time.Unix(tc.bucket, 0).Truncate(tc.step)
		found := false
		for i, entry := range entries {
			bucket, err := time.Parse(time.RFC3339, entry.Time)
			require.NoError(t, err)
			require.True(t, bucket.Equal(bucket.Truncate(tc.step)), "unaligned bucket: %s", entry.Time)
			if i > 0 {
				previous, err := time.Parse(time.RFC3339, entries[i-1].Time)
				require.NoError(t, err)
				require.Equal(t, tc.step, bucket.Sub(previous))
			}
			if bucket.Equal(wantBucket) {
				require.Equal(t, tc.total, entry.Total, "%s fixture bucket %s", tc.window, entry.Time)
				found = true
			} else {
				require.Zero(t, entry.Total, "%s unexpected data in %s", tc.window, entry.Time)
			}
		}
		require.True(t, found, "%s missing fixture bucket %s", tc.window, wantBucket)
	}
}

// testDashboardChartClientFilter covers the "charts can be filtered by client" scenario.
func testDashboardChartClientFilter(t *testing.T, fixture dashboardFixture) {
	t.Helper()

	var entries []TrendEntry
	rec := apiRequest(t, http.MethodGet, "/api/stats/hourly_trend?range=1h&client=client-alpha", &entries)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET hourly_trend returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(entries) != 60 {
		t.Fatalf("got %d points, want 60", len(entries))
	}

	wantBucket := time.Unix(fixture.minuteBucket, 0)
	found := false
	for _, entry := range entries {
		bucket, err := time.Parse(time.RFC3339, entry.Time)
		require.NoError(t, err)
		if bucket.Equal(wantBucket) {
			require.Equal(t, uint64(4), entry.Total)
			require.Equal(t, uint64(1), entry.Blocked)
			found = true
		} else {
			require.Zero(t, entry.Total, "unexpected client data in %s", entry.Time)
			require.Zero(t, entry.Blocked, "unexpected blocked data in %s", entry.Time)
		}
	}
	require.True(t, found, "missing client fixture bucket %s", wantBucket)

	// An unknown client produces an empty series.
	var unknown []TrendEntry
	rec = apiRequest(t, http.MethodGet, "/api/stats/hourly_trend?range=1h&client=does-not-exist", &unknown)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET hourly_trend returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(unknown) != 60 {
		t.Fatalf("got %d points, want 60", len(unknown))
	}

	for i, entry := range unknown {
		if entry.Total != 0 || entry.Blocked != 0 {
			t.Fatalf("point %d is not empty: %+v", i, entry)
		}
	}
}

func testDashboardChartFourHourBuckets(t *testing.T, fixture dashboardFixture) {
	t.Helper()

	start := time.Unix(fixture.hourBucket, 0).Truncate(4 * time.Hour).Add(-8 * time.Hour)
	deltas := []storage.MetricsDelta{
		{Total: 2, Blocked: 1, Cached: 1, TotalLatencyMs: 20},
		{Total: 4, Blocked: 1, Cached: 2, TotalLatencyMs: 80},
		{Total: 6, Blocked: 1, Cached: 3, TotalLatencyMs: 180},
		{Total: 8, Blocked: 1, Cached: 4, TotalLatencyMs: 320},
		{Total: 9, Blocked: 2, Cached: 3, TotalLatencyMs: 450},
	}
	inputs := make([]storage.MetricInput, 0, len(deltas))
	for i, delta := range deltas {
		inputs = append(inputs, storage.MetricInput{
			Dimension: storage.DimensionClient, Granularity: storage.GranularityHour,
			Entity: "four-hour-client", BucketStart: start.Add(time.Duration(i) * time.Hour).Unix(),
			Delta: delta,
		})
	}
	batch, err := storage.NewBatch()
	require.NoError(t, err)
	require.NoError(t, storage.UpsertMetrics(batch, inputs))
	require.NoError(t, storage.CommitBatch(batch))

	var entries []TrendEntry
	response := apiRequest(t, http.MethodGet, "/api/stats/hourly_trend?range=30d&client=four-hour-client", &entries)
	require.Equal(t, http.StatusOK, response.Code)
	require.Len(t, entries, 180)
	var populated []TrendEntry
	for _, entry := range entries {
		if entry.Total > 0 {
			populated = append(populated, entry)
		} else {
			require.Zero(t, entry.Blocked)
			require.Zero(t, entry.Cached)
			require.Zero(t, entry.AverageLatency)
		}
	}
	require.Equal(t, []TrendEntry{
		{Time: start.Format(time.RFC3339), Total: 20, Blocked: 4, Cached: 10, AverageLatency: 30},
		{Time: start.Add(4 * time.Hour).Format(time.RFC3339), Total: 9, Blocked: 2, Cached: 3, AverageLatency: 50},
	}, populated)
}

// testDashboardQueryTypes covers the "query type breakdown uses the day metric" scenario.
func testDashboardQueryTypes(t *testing.T, _ dashboardFixture) {
	t.Helper()

	var entries []QueryTypeEntry
	rec := apiRequest(t, http.MethodGet, "/api/stats/query_types?days=1", &entries)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET query_types returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(entries) != 2 {
		t.Fatalf("got %d query types, want 2: %+v", len(entries), entries)
	}

	if entries[0].Type != "A" || entries[0].Count != 10 {
		t.Fatalf("entries[0] = %+v, want A with count 10", entries[0])
	}

	if entries[1].Type != "AAAA" || entries[1].Count != 5 {
		t.Fatalf("entries[1] = %+v, want AAAA with count 5", entries[1])
	}

	if want := float64(10) / float64(15) * 100; entries[0].Percentage != want {
		t.Fatalf("entries[0].Percentage = %v, want %v", entries[0].Percentage, want)
	}
}

// testDashboardDomainSearch covers the "domain search matches the metric entities" scenario.
func testDashboardDomainSearch(t *testing.T, _ dashboardFixture) {
	t.Helper()

	var entries []SearchDomainEntry
	rec := apiRequest(t, http.MethodGet, "/api/stats/search_domains?range=24h&query=alpha", &entries)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET search_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if len(entries) != 1 {
		t.Fatalf("got %d domains, want 1: %+v", len(entries), entries)
	}

	if entries[0].Domain != "alpha.test" || entries[0].Count != 10 {
		t.Fatalf("entries[0] = %+v, want alpha.test with count 10", entries[0])
	}
}

// testDashboardRefresh covers the "refresh invalidates the cached snapshots" scenario.
func testDashboardRefresh(t *testing.T, fixture dashboardFixture) {
	t.Helper()

	// Prime the cache.
	var cached []TopDomainEntry
	rec := apiRequest(t, http.MethodGet, "/api/stats/top_domains?range=24h&limit=50", &cached)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET top_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if containsTopName(cached, "refreshed.test") {
		t.Fatal("refreshed.test must not exist yet")
	}

	// Add a new domain and bump the matching global counters.
	batch, err := storage.NewBatch()
	if err != nil {
		t.Fatalf("storage.NewBatch: %v", err)
	}

	inputs := []storage.MetricInput{
		{
			Dimension: storage.DimensionGlobal, Granularity: storage.GranularityMinute,
			BucketStart: fixture.minuteBucket, Delta: storage.MetricsDelta{Total: 3},
		},
		{
			Dimension: storage.DimensionDomain, Granularity: storage.GranularityMinute,
			BucketStart: fixture.minuteBucket, Entity: "refreshed.test", EntityLabel: "refreshed.test",
			Delta: storage.MetricsDelta{Total: 3},
		},
		{
			Dimension: storage.DimensionGlobal, Granularity: storage.GranularityAllTime,
			BucketStart: 0, Delta: storage.MetricsDelta{Total: 3},
		},
	}

	if err := storage.UpsertMetrics(batch, inputs); err != nil {
		t.Fatalf("storage.UpsertMetrics: %v", err)
	}

	if err := storage.CommitBatch(batch); err != nil {
		t.Fatalf("storage.CommitBatch: %v", err)
	}

	// The cached snapshot is still served until the cache is invalidated.
	var stale []TopDomainEntry
	rec = apiRequest(t, http.MethodGet, "/api/stats/top_domains?range=24h&limit=50", &stale)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET top_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if containsTopName(stale, "refreshed.test") {
		t.Fatal("the cached snapshot must not contain the new domain")
	}

	rec = apiRequest(t, http.MethodPost, "/api/stats/refresh", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST refresh returned %d: %s", rec.Code, rec.Body.String())
	}

	var fresh []TopDomainEntry
	rec = apiRequest(t, http.MethodGet, "/api/stats/top_domains?range=24h&limit=50", &fresh)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET top_domains returned %d: %s", rec.Code, rec.Body.String())
	}

	if !containsTopName(fresh, "refreshed.test") {
		t.Fatal("the refreshed snapshot must contain the new domain")
	}
}

// testDashboardCleanup covers the "cleanup only removes expired history" scenario.
func testDashboardCleanup(t *testing.T, fixture dashboardFixture) {
	t.Helper()

	var cleanup CleanupResponse
	rec := apiRequest(t, http.MethodPost, "/api/stats/cleanup?months=1", &cleanup)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST cleanup returned %d: %s", rec.Code, rec.Body.String())
	}

	if cleanup.Months != 1 {
		t.Fatalf("cleanup months = %d, want 1", cleanup.Months)
	}

	// The expired global hour bucket and the expired domain day bucket are
	// removed, the global day bucket is kept.
	if cleanup.MetricsDeleted != 2 {
		t.Fatalf("cleanup deleted %d metrics, want 2", cleanup.MetricsDeleted)
	}

	if cleanup.QueryLogsDeleted != 1 {
		t.Fatalf("cleanup deleted %d query logs, want 1", cleanup.QueryLogsDeleted)
	}

	rows, err := storage.GetMetricSeries(
		storage.DimensionGlobal, storage.GranularityHour, "", fixture.oldHour, fixture.oldHour)
	if err != nil {
		t.Fatalf("storage.GetMetricSeries: %v", err)
	}

	if len(rows) != 0 {
		t.Fatal("the expired global hour bucket survived the cleanup")
	}

	rows, err = storage.GetMetricSeries(
		storage.DimensionDomain, storage.GranularityDay, "old.test", fixture.oldDay, fixture.oldDay)
	if err != nil {
		t.Fatalf("storage.GetMetricSeries: %v", err)
	}

	if len(rows) != 0 {
		t.Fatal("the expired domain day bucket survived the cleanup")
	}

	rows, err = storage.GetMetricSeries(
		storage.DimensionGlobal, storage.GranularityDay, "", fixture.oldDay, fixture.oldDay)
	if err != nil {
		t.Fatalf("storage.GetMetricSeries: %v", err)
	}

	if len(rows) != 1 {
		t.Fatal("the global daily history must survive the cleanup")
	}

	rows, err = storage.GetMetricSeries(
		storage.DimensionGlobal, storage.GranularityHour, "", fixture.hourBucket, fixture.hourBucket)
	if err != nil {
		t.Fatalf("storage.GetMetricSeries: %v", err)
	}

	if len(rows) != 1 {
		t.Fatal("the recent global hour bucket must survive the cleanup")
	}

	// The all-time counter is preserved even though the history is gone.
	stats, err := storage.GetGlobalStats(storage.GranularityAllTime, 0)
	if err != nil {
		t.Fatalf("storage.GetGlobalStats: %v", err)
	}

	if stats.Total != 80 {
		t.Fatalf("all-time total after cleanup = %d, want 80", stats.Total)
	}

	page, err := storage.GetQueryLogsPage(t.Context(), "", 100, "", "", "", "")
	if err != nil {
		t.Fatalf("storage.GetQueryLogsPage: %v", err)
	}

	if len(page.Entries) != 1 {
		t.Fatalf("got %d query log rows, want 1", len(page.Entries))
	}

	if page.Entries[0].Domain != "recent.test" {
		t.Fatalf("surviving query log = %q, want recent.test", page.Entries[0].Domain)
	}

	var response map[string]json.RawMessage
	apiRequest(t, http.MethodGet, "/api/logs/query", &response)
	if _, present := response["totalCount"]; present {
		t.Fatal("query log pagination must not report the lifetime total as a row count")
	}
	var items []QueryLogItem
	if err := json.Unmarshal(response["items"], &items); err != nil {
		t.Fatalf("query log IDs must be strings: %v", err)
	}
	if len(items) != 1 || items[0].ID == "" {
		t.Fatalf("query log API items = %+v, want one entry with a string ID", items)
	}
}

// testDashboardCleanupRange covers the "cleanup rejects an out-of-range window" scenario.
func testDashboardCleanupRange(t *testing.T, _ dashboardFixture) {
	t.Helper()

	rec := apiRequest(t, http.MethodPost, "/api/stats/cleanup?months=13", nil)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST cleanup returned %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

// seedDashboardMetrics writes the metric fixtures used by the dashboard tests.
func seedDashboardMetrics(t *testing.T) dashboardFixture {
	t.Helper()

	now := time.Now()

	fixture := dashboardFixture{
		// Exercise charts after the minute containing the fixture has ended.
		minuteBucket: storage.BucketStart(now.Add(-time.Minute), storage.GranularityMinute),
		hourBucket:   storage.BucketStart(now, storage.GranularityHour),
		dayBucket:    storage.DayBucket(now),
	}

	old := now.AddDate(0, -3, 0)
	fixture.oldHour = storage.BucketStart(old, storage.GranularityHour)
	fixture.oldDay = storage.DayBucket(old)

	fixtureInputs := []storage.MetricInput{
		// Hour buckets drive the 7d/30d charts.
		{
			Dimension: storage.DimensionGlobal, Granularity: storage.GranularityHour,
			BucketStart: fixture.hourBucket,
			Delta:       storage.MetricsDelta{Total: 77, Blocked: 8},
		},
		{
			Dimension: storage.DimensionDomain, Granularity: storage.GranularityHour,
			BucketStart: fixture.hourBucket, Entity: "alpha.test", EntityLabel: "alpha.test",
			Delta: storage.MetricsDelta{Total: 10, Blocked: 2},
		},
		{
			Dimension: storage.DimensionDomain, Granularity: storage.GranularityHour,
			BucketStart: fixture.hourBucket, Entity: "beta.test", EntityLabel: "beta.test",
			Delta: storage.MetricsDelta{Total: 5, Blocked: 5},
		},
		{
			Dimension: storage.DimensionDomain, Granularity: storage.GranularityHour,
			BucketStart: fixture.hourBucket, Entity: "gamma.test", EntityLabel: "gamma.test",
			Delta: storage.MetricsDelta{Total: 1},
		},
		{
			// zz-tail.test has the lowest traffic, so it falls outside of the
			// Top 50 list, but it is ranked in the blocked list.
			Dimension: storage.DimensionDomain, Granularity: storage.GranularityHour,
			BucketStart: fixture.hourBucket, Entity: "zz-tail.test", EntityLabel: "zz-tail.test",
			Delta: storage.MetricsDelta{Total: 1, Blocked: 1},
		},
		{
			Dimension: storage.DimensionClient, Granularity: storage.GranularityHour,
			BucketStart: fixture.hourBucket, Entity: "client-alpha", EntityLabel: "client-alpha",
			Delta: storage.MetricsDelta{Total: 4, Blocked: 1},
		},
		{
			Dimension: storage.DimensionClient, Granularity: storage.GranularityHour,
			BucketStart: fixture.hourBucket, Entity: "client-beta", EntityLabel: "client-beta",
			Delta: storage.MetricsDelta{Total: 2},
		},
		// Day granularity drives the query type breakdown and the long-term
		// history that survives a cleanup.
		{
			Dimension: storage.DimensionGlobal, Granularity: storage.GranularityDay,
			BucketStart: fixture.dayBucket,
			Delta:       storage.MetricsDelta{Total: 77, Blocked: 8},
		},
		{
			Dimension: storage.DimensionQueryType, Granularity: storage.GranularityDay,
			BucketStart: fixture.dayBucket, Entity: "A", EntityLabel: "A",
			Delta: storage.MetricsDelta{Total: 10, Blocked: 4},
		},
		{
			Dimension: storage.DimensionQueryType, Granularity: storage.GranularityDay,
			BucketStart: fixture.dayBucket, Entity: "AAAA", EntityLabel: "AAAA",
			Delta: storage.MetricsDelta{Total: 5},
		},
		// Expired history.
		{
			Dimension: storage.DimensionGlobal, Granularity: storage.GranularityHour,
			BucketStart: fixture.oldHour,
			Delta:       storage.MetricsDelta{Total: 5, Blocked: 1},
		},
		{
			Dimension: storage.DimensionGlobal, Granularity: storage.GranularityDay,
			BucketStart: fixture.oldDay,
			Delta:       storage.MetricsDelta{Total: 5, Blocked: 1},
		},
		{
			Dimension: storage.DimensionDomain, Granularity: storage.GranularityDay,
			BucketStart: fixture.oldDay, Entity: "old.test", EntityLabel: "old.test",
			Delta: storage.MetricsDelta{Total: 5, Blocked: 1},
		},
		// The all-time counter is never removed by a cleanup.
		{
			Dimension: storage.DimensionGlobal, Granularity: storage.GranularityAllTime,
			BucketStart: 0,
			Delta:       storage.MetricsDelta{Total: 77, Blocked: 8},
		},
	}

	// 60 filler domains push the source set well beyond the Top 50 cap.
	inputs := make([]storage.MetricInput, 0, len(fixtureInputs)+60)
	inputs = append(inputs, fixtureInputs...)

	for i := range 60 {
		name := fmt.Sprintf("zz-filler-%02d.test", i)

		inputs = append(inputs, storage.MetricInput{
			Dimension: storage.DimensionDomain, Granularity: storage.GranularityHour,
			BucketStart: fixture.hourBucket, Entity: name, EntityLabel: name,
			Delta: storage.MetricsDelta{Total: 1},
		})
	}
	// Mirror current hour data so short-range charts and rankings share the same queries.
	for _, input := range inputs {
		if input.Granularity == storage.GranularityHour && input.BucketStart == fixture.hourBucket {
			input.Granularity = storage.GranularityMinute
			input.BucketStart = fixture.minuteBucket
			inputs = append(inputs, input)
		}
	}

	batch, err := storage.NewBatch()
	if err != nil {
		t.Fatalf("storage.NewBatch: %v", err)
	}

	if err := storage.UpsertMetrics(batch, inputs); err != nil {
		t.Fatalf("storage.UpsertMetrics: %v", err)
	}

	if err := storage.CommitBatch(batch); err != nil {
		t.Fatalf("storage.CommitBatch: %v", err)
	}

	// One expired and one recent query log row.
	logs := []*storage.QueryLogEntry{
		{
			Timestamp: old.UnixMilli(), ClientIP: "70.0.0.1", Domain: "old.test",
			QueryType: "A", ResponseType: "BLOCKED",
		},
		{
			Timestamp: now.UnixMilli(), ClientIP: "70.0.0.2", ClientName: "recent-client",
			Domain: "recent.test", QueryType: "A", ResponseType: "RESOLVED",
		},
	}

	batch, err = storage.NewBatch()
	if err != nil {
		t.Fatalf("storage.NewBatch: %v", err)
	}

	if err := storage.BatchInsertQueryLogs(logs, batch); err != nil {
		t.Fatalf("storage.BatchInsertQueryLogs: %v", err)
	}

	if err := storage.CommitBatch(batch); err != nil {
		t.Fatalf("storage.CommitBatch: %v", err)
	}

	return fixture
}

// dashboardTestHandler wires the dashboard handlers into a test router.
func dashboardTestHandler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/stats/summary", func(w http.ResponseWriter, r *http.Request) {
		handleStatsSummary(w, r, func() int { return 0 })
	})
	mux.HandleFunc("/api/stats/hourly_trend", handleHourlyTrend)
	mux.HandleFunc("/api/stats/top_domains", handleTopDomains)
	mux.HandleFunc("/api/stats/top_clients", handleTopClients)
	mux.HandleFunc("/api/stats/search_domains", handleSearchDomains)
	mux.HandleFunc("/api/stats/search_clients", handleSearchClients)
	mux.HandleFunc("/api/stats/query_types", handleQueryTypesBreakdown)
	mux.HandleFunc("/api/logs/query", handleQueryLogs)
	mux.HandleFunc("/api/stats/refresh", handleRefreshStats)
	mux.HandleFunc("/api/stats/cleanup", handleCleanupHistory)

	return mux
}

// apiRequest performs a request against the dashboard handlers and decodes a
// successful JSON response into out.
func apiRequest(t *testing.T, method, path string, out any) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	rec := httptest.NewRecorder()

	dashboardTestHandler().ServeHTTP(rec, req)

	if out != nil && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("decode %s %s: %v", method, path, err)
		}
	}

	return rec
}

// containsTopName reports whether one of the ranked entries carries the name.
func containsTopName(entries []TopDomainEntry, name string) bool {
	for _, entry := range entries {
		if entry.Name == name {
			return true
		}
	}

	return false
}
