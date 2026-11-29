package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/denyzer/storage"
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
