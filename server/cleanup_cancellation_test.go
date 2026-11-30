package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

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
WHEN NEW.dimension = 'meta' BEGIN SELECT RAISE(ABORT, 'maintenance unavailable'); END`)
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
}
