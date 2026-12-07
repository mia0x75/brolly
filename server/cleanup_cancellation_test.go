package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestHistoryCleanupOutlivesOrdinaryWriteTimeout(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[http2], func(t *testing.T) {
			require.NoError(t, storage.CloseDB())
			require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "slow-cleanup.db")))
			t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
			locked, release, unlocked := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				unlocked <- storage.WithWindowRollupUpdateContext(t.Context(), func() error {
					close(locked)
					<-release

					return nil
				})
			}()
			<-locked
			defer func() { require.NoError(t, <-unlocked) }()
			started := make(chan struct{})
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				handleCleanupHistory(w, r)
			})
			server := httptest.NewUnstartedServer(newHTTPServer("admin", handler, &config.Config{}).inner.Handler)
			const ordinaryTimeout = 250 * time.Millisecond
			server.Config.WriteTimeout = ordinaryTimeout
			server.EnableHTTP2 = http2
			server.StartTLS()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			finished := make(chan error, 1)
			go func() {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/stats/cleanup", nil)
				if err != nil {
					finished <- err

					return
				}
				resp, err := server.Client().Do(req)
				if err == nil {
					defer resp.Body.Close()
					_, err = io.ReadAll(resp.Body)
					if resp.StatusCode != http.StatusOK {
						err = fmt.Errorf("cleanup status: %d", resp.StatusCode)
					}
				}
				finished <- err
			}()
			select {
			case <-started:
			case err := <-finished:
				close(release)
				t.Fatalf("cleanup request did not reach its handler: %v", err)
			case <-ctx.Done():
				close(release)
				t.Fatal("cleanup request did not start before its deadline")
			}
			time.Sleep(2 * ordinaryTimeout)
			close(release)
			require.NoError(t, <-finished)
		})
	}
}

func TestHistoryCleanupHonorsRequestCancellation(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "cancel-cleanup.db")))
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	batch, err := storage.NewBatch()
	require.NoError(t, err)
	defer storage.RollbackBatch(batch)
	require.NoError(t, storage.BatchInsertQueryLogs([]*storage.QueryLogEntry{{
		Timestamp: time.Now().AddDate(-1, 0, 0).UnixMilli(), Domain: "cancel-cleanup.test",
	}}, batch))
	require.NoError(t, storage.CommitBatch(batch))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/stats/cleanup?months=1", nil)
	rec := httptest.NewRecorder()
	handleCleanupHistory(rec, req)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	page, err := storage.GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
}

func TestHistoryCleanupReportsPartialProgress(t *testing.T) {
	t.Cleanup(log.SaveSettings(log.Log()))
	log.SetLevel(log.Log(), slog.LevelInfo)
	log.SetOutput(log.Log(), io.Discard)
	recorder, stop := log.Capture(log.Log())
	t.Cleanup(stop)
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() {
		require.NoError(t, storage.CloseDB())
		invalidateDashboardCache()
	})
	path := filepath.Join(t.TempDir(), "partial-cleanup.db")
	require.NoError(t, storage.InitDB(path))
	now := time.Now()
	require.NoError(t, storage.BatchInsertQueryLogs([]*storage.QueryLogEntry{
		{Timestamp: now.AddDate(0, -2, 0).UnixMilli(), Domain: "expired.example"},
		{Timestamp: now.UnixMilli(), Domain: "recent.example"},
	}))
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER fail_rollups BEFORE INSERT ON metrics
WHEN NEW.kind_id IN (SELECT id FROM kinds WHERE dimension='meta') BEGIN SELECT RAISE(ABORT, 'maintenance unavailable'); END`)
	require.NoError(t, err)
	dashboardCache.mu.Lock()
	generation := dashboardCache.generation
	dashboardCache.mu.Unlock()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/stats/cleanup?months=1", nil)
	response := httptest.NewRecorder()
	handleCleanupHistory(response, request)
	require.Equal(t, http.StatusInternalServerError, response.Code)
	page, err := storage.GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
	require.Equal(t, "recent.example", page.Entries[0].Domain)
	var body struct {
		Months           int    `json:"months"`
		QueryLogsDeleted int    `json:"queryLogsDeleted"`
		MetricsDeleted   int    `json:"metricsDeleted"`
		Error            string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.Equal(t, 1, body.Months)
	require.Equal(t, 1, body.QueryLogsDeleted)
	require.Zero(t, body.MetricsDeleted)
	require.Contains(t, body.Error, "maintenance unavailable")
	dashboardCache.mu.Lock()
	after := dashboardCache.generation
	dashboardCache.mu.Unlock()
	require.Greater(t, after, generation, "partial cleanup left dashboard snapshots valid")
	require.Len(t, recorder.Records(), 1)
	record := recorder.LastRecord()
	require.Equal(t, slog.LevelError, record.Level)
	require.Contains(t, record.Message, "History cleanup failed: ")
	require.Contains(t, record.Message, "Query logs before ")
	require.Contains(t, record.Message, ": 1 purged. Metric records: 0 purged.")
	require.Contains(t, record.Message, "maintenance unavailable")
}

func TestHistoryCleanupLogsAtInfo(t *testing.T) {
	t.Cleanup(log.SaveSettings(log.Log()))
	log.SetLevel(log.Log(), slog.LevelInfo)
	log.SetOutput(log.Log(), io.Discard)
	recorder, stop := log.Capture(log.Log())
	t.Cleanup(stop)
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "cleanup-info.db")))
	now := time.Now()
	require.NoError(t, storage.BatchInsertQueryLogs([]*storage.QueryLogEntry{
		{Timestamp: now.AddDate(0, -2, 0).UnixMilli(), Domain: "expired.test"},
		{Timestamp: now.UnixMilli(), Domain: "recent.test"},
	}))
	for _, tc := range []struct {
		name   string
		purged int
	}{
		{name: "expired record", purged: 1},
		{name: "nothing expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder.Reset()
			response := httptest.NewRecorder()
			handleCleanupHistory(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost,
				"/api/stats/cleanup?months=1", nil))
			require.Equal(t, http.StatusOK, response.Code)
			require.Len(t, recorder.Records(), 1)
			record := recorder.LastRecord()
			require.Equal(t, slog.LevelInfo, record.Level)
			cutoffText, ok := strings.CutPrefix(record.Message, "History cleanup completed. Query logs before ")
			require.True(t, ok, "cleanup should report its result in plain English")
			cutoffText, ok = strings.CutSuffix(cutoffText,
				fmt.Sprintf(": %d purged. Metric records: 0 purged.", tc.purged))
			require.True(t, ok)
			cutoff, err := time.Parse(time.DateTime+" Z07:00", cutoffText)
			require.NoError(t, err)
			require.True(t, cutoff.Before(now))
			require.True(t, cutoff.After(now.AddDate(0, -2, 0)))
		})
	}
}
