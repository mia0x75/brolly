package storage

import (
	"context"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func TestQueryLogsPageCancellation(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "cancel.db")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	page, err := GetQueryLogsPage(ctx, "", 10, "", "", "", "")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, page)

	conn, err := getDB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	raw, err := conn.Conn(t.Context())
	require.NoError(t, err)
	started := false
	require.NoError(t, raw.Raw(func(driverConn any) error {
		sqlite, ok := driverConn.(*sqlite3.SQLiteConn)
		require.True(t, ok)

		return sqlite.RegisterFunc("cancel_scan", func() string {
			started = true
			cancel()

			return "other.test"
		}, false)
	}))
	// Shadow the table with a long scan so cancellation happens inside SQLite,
	// rather than while waiting for a connection or before the query starts.
	_, err = raw.ExecContext(t.Context(), `CREATE TEMP VIEW query_logs AS
WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n < 100000000)
SELECT n+length(cancel_scan()) AS id, 0 AS timestamp, 0 AS client_id, 0 AS domain_id,
1 AS query_type_code, '' AS query_type, 1 AS response_type_code, '' AS response_type,
'' AS reason, 0 AS duration_ms FROM numbers`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	page, err = GetQueryLogsPage(ctx, "", 10, "", "", "", "")
	require.True(t, started)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, page)
	_, err = conn.ExecContext(t.Context(), "DROP VIEW temp.query_logs")
	require.NoError(t, err)
	page, err = GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Empty(t, page.Entries)
}

func TestQueryLogsCursorPreservesInt64(t *testing.T) {
	for _, id := range []int64{1<<31 + 1, 1<<53 + 1, math.MaxInt64} {
		t.Run(strconv.FormatInt(id, 10), func(t *testing.T) {
			cursor := formatQueryLogsCursor(&QueryLogReadEntry{ID: id})
			got, err := parseQueryLogsCursor(cursor)
			require.NoError(t, err)
			require.Equal(t, id, got)
		})
	}
	t.Run("overflow", func(t *testing.T) {
		_, err := parseQueryLogsCursor("9223372036854775808")
		require.Error(t, err)
	})
}

func TestQueryLogsPagePreservesInt64(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "large-ids.db")))
	conn, err := getDB()
	require.NoError(t, err)
	ids := []int64{1<<31 + 1, 1<<53 + 1, math.MaxInt64}
	for _, id := range ids {
		_, err := conn.ExecContext(t.Context(), `
INSERT INTO query_logs (id, timestamp, client_id, domain_id, query_type_code, response_type_code, reason, duration_ms)
VALUES (?, 0, 0, 0, 1, 1, '', 0)`, id)
		require.NoError(t, err)
	}
	cursor := ""
	for i, id := range slices.Backward(ids) {
		page, err := GetQueryLogsPage(t.Context(), cursor, 1, "", "", "", "")
		require.NoError(t, err)
		require.Len(t, page.Entries, 1)
		require.Equal(t, id, page.Entries[0].ID)
		require.Equal(t, i > 0, page.HasMore)
		cursor = page.NextCursor
	}
}

func TestQueryLogsPageUnicodeSearch(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "unicode-search.db")))
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{
		{Domain: "münchen.example", ClientIP: "2001:DB8::1", ClientName: "CAFÉ"},
		{Domain: "MÜNCHEN.example", ClientIP: "192.0.2.1", ClientName: "café"},
		{Domain: `literal%_\ü.example`, ClientName: `device%_\É`},
		{Domain: "literal-other.example", ClientName: "device-other"},
	}))
	for _, tc := range []struct {
		name, search, client string
		want                 int
	}{
		{"uppercase domain", "MÜNCHEN", "", 2},
		{"lowercase domain", "münchen", "", 2},
		{"uppercase client", "", "CAFÉ", 2},
		{"lowercase client", "", "café", 2},
		{"IPv6 case", "", "2001:db8::1", 1},
		{"literal domain metacharacters", `%_\Ü`, "", 1},
		{"literal client metacharacters", "", `%_\é`, 1},
		{"literal domain percent", "%", "", 1},
		{"literal domain underscore", "_", "", 1},
		{"literal domain backslash", `\`, "", 1},
		{"literal client percent", "", "%", 1},
		{"literal client underscore", "", "_", 1},
		{"literal client backslash", "", `\`, 1},
		{"combined filters", "MÜNCHEN", "café", 2},
		{"unmatched domain", "other-ü", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := GetQueryLogsPage(t.Context(), "", 10, tc.search, "", tc.client, "")
			require.NoError(t, err)
			require.Len(t, page.Entries, tc.want)
		})
	}
	page, err := GetQueryLogsPage(t.Context(), "", 1, "MÜNCHEN", "", "café", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.True(t, page.HasMore)
	older, err := GetQueryLogsPage(t.Context(), page.NextCursor, 1, "MÜNCHEN", "", "café", "")
	require.NoError(t, err)
	require.Len(t, older.Entries, 1)
	require.Less(t, older.Entries[0].ID, page.Entries[0].ID)
	require.False(t, older.HasMore)
}

func TestRetentionCutoff(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	asuncion, err := time.LoadLocation("America/Asuncion")
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		now    time.Time
		months int
		want   time.Time
	}{
		{
			"midnight DST gap on first day", time.Date(2023, time.October, 15, 12, 34, 56, 789, asuncion), 1,
			time.Date(2023, time.September, 15, 12, 34, 56, 789, asuncion),
		},
		{
			"non-leap month end", time.Date(2025, time.March, 31, 12, 34, 56, 789, time.UTC), 1,
			time.Date(2025, time.February, 28, 12, 34, 56, 789, time.UTC),
		},
		{
			"leap month end", time.Date(2024, time.March, 31, 12, 34, 56, 789, time.UTC), 1,
			time.Date(2024, time.February, 29, 12, 34, 56, 789, time.UTC),
		},
		{
			"short month", time.Date(2025, time.May, 31, 12, 0, 0, 0, time.UTC), 1,
			time.Date(2025, time.April, 30, 12, 0, 0, 0, time.UTC),
		},
		{
			"year boundary", time.Date(2025, time.January, 31, 12, 0, 0, 0, time.UTC), 2,
			time.Date(2024, time.November, 30, 12, 0, 0, 0, time.UTC),
		},
		{
			"minimum retention", time.Date(2025, time.March, 31, 12, 0, 0, 0, time.UTC), 0,
			time.Date(2025, time.February, 28, 12, 0, 0, 0, time.UTC),
		},
		{
			"maximum retention", time.Date(2024, time.February, 29, 12, 0, 0, 0, time.UTC), 13,
			time.Date(2023, time.February, 28, 12, 0, 0, 0, time.UTC),
		},
		{
			"spring DST", time.Date(2025, time.March, 31, 12, 34, 56, 789, newYork), 1,
			time.Date(2025, time.February, 28, 12, 34, 56, 789, newYork),
		},
		{
			"autumn DST", time.Date(2025, time.November, 30, 12, 34, 56, 789, newYork), 1,
			time.Date(2025, time.October, 30, 12, 34, 56, 789, newYork),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := retentionCutoff(tc.now, tc.months)
			require.Equal(t, tc.want, got)
			require.Same(t, tc.now.Location(), got.Location())
		})
	}
}

func TestCleanupPreservesFullDashboardHistory(t *testing.T) {
	for _, tc := range []struct {
		name        string
		months      int
		start       time.Time
		logsDeleted int
	}{
		{"short month", 1, time.Date(2026, time.February, 13, 16, 0, 0, 0, time.UTC), 3},
		{"aligned source bucket", 1, time.Date(2026, time.February, 13, 12, 0, 0, 0, time.UTC), 3},
		{"longer configuration", 2, time.Date(2026, time.January, 20, 16, 0, 0, 0, time.UTC), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetStorageState()
			t.Cleanup(resetStorageState)
			require.NoError(t, InitDB(filepath.Join(t.TempDir(), "retention.db")))
			now := time.Date(2026, time.March, 15, 12, 35, 0, 0, time.UTC)
			chartStart := tc.start
			firstWindowDay := time.Date(2026, time.February, 14, 0, 0, 0, 0, time.UTC)
			old := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			batch, err := NewBatch()
			require.NoError(t, err)
			defer RollbackBatch(batch)
			for _, at := range []time.Time{old, chartStart, firstWindowDay, now} {
				require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{
					Timestamp: at.UnixMilli(), Domain: "history.test", QueryType: "A", ResponseType: "RESOLVED",
				}}, batch))
				for _, granularity := range []string{GranularityMinute, GranularityHour, GranularityDay} {
					for _, dimension := range cleanupDimensions() {
						require.NoError(t, UpsertMetrics(batch, []MetricInput{{
							Dimension: dimension, Granularity: granularity, BucketStart: BucketStart(at, granularity),
							Entity: "history.test", EntityLabel: "history.test", Delta: MetricsDelta{Total: 7, Blocked: 2},
						}}))
					}
				}
			}
			require.NoError(t, CommitBatch(batch))

			result, err := cleanUpContext(t.Context(), tc.months, now)
			require.NoError(t, err)
			require.Equal(t, tc.logsDeleted, result.QueryLogsDeleted)
			require.Equal(t, 11, result.MetricsDeleted)
			page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
			require.NoError(t, err)
			require.Len(t, page.Entries, 4-tc.logsDeleted)
			require.Equal(t, now.UnixMilli(), page.Entries[0].Timestamp)

			for _, granularity := range []string{GranularityMinute, GranularityHour, GranularityDay} {
				for _, dimension := range cleanupDimensions() {
					rows, err := GetMetricSeries(dimension, granularity, "history.test",
						BucketStart(chartStart, granularity), BucketStart(now, granularity))
					require.NoError(t, err)
					require.Len(t, rows, 3, "%s/%s lost dashboard history", dimension, granularity)
					require.EqualValues(t, 7, rows[0].Total)
					require.EqualValues(t, 2, rows[0].Blocked)
				}
			}

			windowRollupsReady.Store(false)
			require.NoError(t, MaintainWindowRollupsContext(t.Context(), now))
			for _, dimension := range []string{DimensionDomain, DimensionClient} {
				fallback, err := GetTopEntities(dimension, GranularityDay, firstWindowDay.Unix(), DayBucket(now))
				require.NoError(t, err)
				require.Len(t, fallback, 1)
				require.EqualValues(t, 14, fallback[0].Total)
				rows, err := GetTopEntities(dimension, GranularityWindow30d, 0, 0)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, fallback, rows)
			}
		})
	}
}

func TestCleanupReturnsActualCutoff(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "cutoff.db")))
	now := time.Date(2025, time.March, 31, 12, 34, 56, 789000000, time.UTC)
	cutoff := time.Date(2025, time.February, 28, 12, 34, 56, 789000000, time.UTC)
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{
		{Timestamp: cutoff.Add(-time.Millisecond).UnixMilli(), Domain: "expired.test"},
		{Timestamp: cutoff.UnixMilli(), Domain: "boundary.test"},
	}))
	result, err := cleanUpContext(t.Context(), 1, now)
	require.NoError(t, err)
	require.Equal(t, cutoff, result.Cutoff)
	require.Equal(t, 1, result.QueryLogsDeleted)
	page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, "boundary.test", page.Entries[0].Domain)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err = cleanUpContext(ctx, 1, now)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, cutoff, result.Cutoff)
	require.Zero(t, result.QueryLogsDeleted)
}
