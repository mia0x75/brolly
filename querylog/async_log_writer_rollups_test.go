package querylog

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestAsyncLogWriterPreservesLogsDuringRollupFailure(t *testing.T) {
	for _, failure := range []string{"initialization", "flush"} {
		t.Run(failure, func(t *testing.T) {
			require.NoError(t, storage.CloseDB())
			t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
			path := filepath.Join(t.TempDir(), "rollups.db")
			now := time.Now()
			entry := &LogEntry{
				Start: now, QuestionName: "rollup-failure.test.", QuestionType: "A",
				ClientNames: []string{"rollup-client"}, ResponseType: "BLOCKED", DurationMs: 5,
			}
			newWriter := func() *AsyncLogWriter {
				t.Helper()
				w, err := NewAsyncLogWriter(t.Context(), path, config.QueryLogRetention{}, time.Hour, 100)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, w.Close()) })

				return w
			}
			w := newWriter()
			w.Write(entry)
			require.NoError(t, w.Close())
			conn, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			if failure == "initialization" {
				require.NoError(t, storage.CloseDB())
				// A clean restart reuses its rollups, so recovery needs an invalid watermark.
				_, err = conn.ExecContext(t.Context(), `UPDATE metrics SET total = 0 WHERE kind_id IN (SELECT id FROM kinds WHERE granularity = 'window_state')`)
				require.NoError(t, err)
			} else {
				w = newWriter()
			}
			_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER fail_rollup BEFORE INSERT ON metrics
WHEN NEW.kind_id IN (SELECT id FROM kinds WHERE dimension = 'meta') AND NEW.entity_id = (SELECT id FROM entities WHERE value = 'window_30d')
BEGIN SELECT RAISE(ABORT, 'rollup unavailable'); END`)
			require.NoError(t, err)
			if failure == "initialization" {
				w = newWriter()
			} else {
				require.ErrorContains(t, storage.MaintainWindowRollups(now.AddDate(0, 0, 1)), "rollup unavailable")
			}
			require.False(t, storage.WindowRollupsReady())
			for range 2 {
				w.Write(entry)
			}
			w.RecordDrop()
			w.RecordError()
			require.NoError(t, w.Close())
			require.False(t, storage.WindowRollupsReady())
			page, err := storage.GetQueryLogsPage(t.Context(), "", 10, "rollup-failure.test", "", "", "")
			require.NoError(t, err)
			require.Len(t, page.Entries, 3)
			counters, err := storage.GetGlobalStats(storage.GranularityAllTime, 0)
			require.NoError(t, err)
			require.Equal(t, uint64(5), counters.Total)
			require.Equal(t, uint64(3), counters.Blocked)
			require.Equal(t, uint64(1), counters.Dropped)
			require.Equal(t, uint64(1), counters.Errors)
			assertWriterRollupCounts(t, 1)

			_, err = conn.ExecContext(t.Context(), "DROP TRIGGER fail_rollup")
			require.NoError(t, err)
			for range 2 {
				require.NoError(t, storage.MaintainWindowRollups(now))
				assertWriterRollupCounts(t, 3)
			}
			w = newWriter()
			w.Write(entry)
			require.NoError(t, w.Close())
			assertWriterRollupCounts(t, 4)
		})
	}
}

func assertWriterRollupCounts(t *testing.T, want uint64) {
	t.Helper()
	for _, granularity := range []string{storage.GranularityWindow7d, storage.GranularityWindow30d} {
		for _, dimension := range []string{storage.DimensionDomain, storage.DimensionClient} {
			rows, err := storage.GetTopEntities(dimension, granularity, 0, 0)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, want, rows[0].Total)
			require.Equal(t, want, rows[0].Blocked)
		}
	}
}

func TestAsyncLogWriterReusesCompleteRollupsAfterRestart(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	path := filepath.Join(t.TempDir(), "restart.db")
	entry := &LogEntry{
		Start: time.Now(), QuestionName: "restart.test.", QuestionType: "A",
		ClientNames: []string{"restart-client"}, ResponseType: "BLOCKED",
	}
	w, err := NewAsyncLogWriter(t.Context(), path, config.QueryLogRetention{}, time.Hour, 100)
	require.NoError(t, err)
	w.Write(entry)
	require.NoError(t, w.Close())
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER reject_rebuild BEFORE DELETE ON metrics
WHEN OLD.kind_id IN (SELECT id FROM kinds WHERE granularity IN ('window_7d','window_30d'))
BEGIN SELECT RAISE(ABORT, 'unexpected full rebuild'); END`)
	require.NoError(t, err)
	require.NoError(t, storage.CloseDB())
	w, err = NewAsyncLogWriter(t.Context(), path, config.QueryLogRetention{}, time.Hour, 100)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	// Startup cleanup can temporarily clear readiness while holding the maintenance lock.
	require.NoError(t, storage.WithWindowRollupUpdateContext(t.Context(), func() error {
		require.True(t, storage.WindowRollupsReady(), "normal restart rebuilt complete windows")

		return nil
	}))
	w.Write(entry)
	require.NoError(t, w.Close())
	assertWriterRollupCounts(t, 2)
}

func TestRollupOutagePreservesBaseWriteErrors(t *testing.T) {
	for _, table := range []string{"query_logs", "metrics"} {
		t.Run(table, func(t *testing.T) {
			require.NoError(t, storage.CloseDB())
			t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
			path := filepath.Join(t.TempDir(), "base-failure.db")
			require.NoError(t, storage.InitDB(path))
			conn, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER fail_rollup BEFORE INSERT ON metrics
WHEN NEW.kind_id IN (SELECT id FROM kinds WHERE dimension='meta') BEGIN SELECT RAISE(ABORT, 'rollup unavailable'); END`)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), "CREATE TRIGGER fail_base BEFORE INSERT ON "+table+
				" BEGIN SELECT RAISE(ABORT, 'base unavailable'); END")
			require.NoError(t, err)
			w := &AsyncLogWriter{}
			w.RecordDrop()
			w.RecordError()
			entries := []*storage.QueryLogEntry{{
				Timestamp: time.Now().UnixMilli(), Domain: "base-failure.test", ResponseType: "BLOCKED",
			}}
			agg := newAggregationMaps()
			require.ErrorContains(t, w.flushContext(t.Context(), entries, agg), "base unavailable")
			require.False(t, storage.WindowRollupsReady())
			require.Equal(t, uint64(1), w.dropped.Load())
			require.Equal(t, uint64(1), w.failed.Load())
			page, err := storage.GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
			require.NoError(t, err)
			require.Empty(t, page.Entries)
			counters, err := storage.GetGlobalStats(storage.GranularityAllTime, 0)
			require.NoError(t, err)
			require.Zero(t, counters.Total)
			_, err = conn.ExecContext(t.Context(), "DROP TRIGGER fail_base")
			require.NoError(t, err)
			require.NoError(t, w.flushContext(t.Context(), entries, agg))
			require.NoError(t, w.flushContext(t.Context(), nil, agg))
			counters, err = storage.GetGlobalStats(storage.GranularityAllTime, 0)
			require.NoError(t, err)
			require.Equal(t, uint64(3), counters.Total)
			require.Equal(t, uint64(1), counters.Blocked)
			require.Equal(t, uint64(1), counters.Dropped)
			require.Equal(t, uint64(1), counters.Errors)
		})
	}
}
