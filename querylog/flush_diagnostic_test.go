package querylog

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestHistoryCleanupReportsCutoffAndCommittedCounts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expired int
		fail    bool
	}{
		{name: "empty"},
		{name: "expired records", expired: 2},
		{name: "partial failure", expired: 1, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, storage.CloseDB())
			t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
			restore := log.SaveSettings(log.Log())
			defer restore()
			log.SetLevel(log.Log(), slog.LevelInfo)
			path := filepath.Join(t.TempDir(), "cleanup-info.db")
			require.NoError(t, storage.InitDB(path))
			before := time.Now()
			for range tc.expired {
				require.NoError(t, storage.BatchInsertQueryLogs([]*storage.QueryLogEntry{{
					Timestamp: before.AddDate(0, -2, 0).UnixMilli(), Domain: "expired.test",
				}}))
			}
			if tc.fail {
				conn, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				defer conn.Close()
				_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER fail_rollups BEFORE INSERT ON metrics
WHEN NEW.kind_id IN (SELECT id FROM kinds WHERE dimension='meta')
BEGIN SELECT RAISE(ABORT, 'maintenance unavailable'); END`)
				require.NoError(t, err)
			}
			w := &AsyncLogWriter{diagnostics: make(chan slog.Record, 1)}
			ctx, cancel := context.WithCancel(t.Context())
			var workers sync.WaitGroup
			defer func() { cancel(); workers.Wait() }()
			workers.Go(func() { w.ttlCleanup(ctx) })
			select {
			case record := <-w.diagnostics:
				level := slog.LevelInfo
				if tc.fail {
					level = slog.LevelError
				}
				require.Equal(t, level, record.Level)
				require.Zero(t, record.NumAttrs(), "cleanup details should be in the English message")
				_, cutoffText, ok := strings.Cut(record.Message, "Query logs before ")
				require.True(t, ok, "cleanup did not report its cutoff and purge count")
				cutoffText, counts, ok := strings.Cut(cutoffText, ": ")
				require.True(t, ok)
				require.Equal(t, strconv.Itoa(tc.expired)+" purged. Metric records: 0 purged.", counts)
				cutoff, err := time.Parse(time.DateTime+" Z07:00", cutoffText)
				require.NoError(t, err)
				require.True(t, cutoff.Before(before))
				require.True(t, cutoff.After(before.AddDate(0, -2, 0)))
				if tc.fail {
					require.Contains(t, record.Message, "History cleanup failed: ")
					require.Contains(t, record.Message, "maintenance unavailable")
				} else {
					require.Contains(t, record.Message, "History cleanup completed. ")
				}
			case <-time.After(time.Second):
				t.Fatal("history cleanup was not reported at INFO")
			}
		})
	}
}

func TestFlushDiagnosticDoesNotBlockShutdown(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	restore := log.SaveSettings(log.Log())
	defer restore()
	w, err := NewAsyncLogWriter(context.Background(), filepath.Join(t.TempDir(), "failed.db"), config.QueryLogRetention{}, time.Hour, 1)
	require.NoError(t, err)
	require.NoError(t, storage.CloseDB())
	sink := &stalledLogOutput{entered: make(chan struct{}), release: make(chan struct{})}
	log.SetLevel(log.Log(), slog.LevelError)
	log.SetOutput(log.Log(), sink)
	defer func() {
		close(sink.release)
		_ = w.Close()
	}()
	w.Write(&LogEntry{Start: time.Now(), QuestionName: "failure.example."})
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("flush failure was not reported")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- w.CloseContext(ctx) }()
	select {
	case err := <-closed:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Error("shutdown waited for diagnostic output instead of its deadline")
	}
}

func TestCleanupDiagnosticDoesNotBlockShutdown(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	restore := log.SaveSettings(log.Log())
	defer restore()
	sink := &stalledLogOutput{entered: make(chan struct{}), release: make(chan struct{})}
	log.SetLevel(log.Log(), slog.LevelDebug)
	log.SetOutput(log.Log(), sink)
	w, err := NewAsyncLogWriter(context.Background(), filepath.Join(t.TempDir(), "cleanup.db"), config.QueryLogRetention{}, time.Hour, 1)
	require.NoError(t, err)
	defer func() {
		close(sink.release)
		_ = w.Close()
	}()
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("cleanup diagnostic was not delivered")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- w.CloseContext(ctx) }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Error("shutdown waited for maintenance diagnostic output")
	}
}
