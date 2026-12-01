package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMetricHandlersHonorCanceledRequests(t *testing.T) {
	require.NoError(t, storage.InitDB(filepath.Join(t.TempDir(), "cancel.db")))
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	invalidateDashboardCache()
	t.Cleanup(invalidateDashboardCache)
	for _, tc := range []struct {
		name    string
		query   string
		handler http.HandlerFunc
	}{
		{name: "global trend", query: "range=30d", handler: handleHourlyTrend},
		{name: "client trend", query: "range=1h&client=MOCK_CLIENT", handler: handleHourlyTrend},
		{name: "all-time query types", handler: handleQueryTypesBreakdown},
		{name: "daily query types", query: "days=7", handler: handleQueryTypesBreakdown},
		{name: "summary", handler: func(w http.ResponseWriter, r *http.Request) { handleStatsSummary(w, r, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?"+tc.query, nil)
			response := httptest.NewRecorder()
			tc.handler(response, request)
			assert.Equal(t, http.StatusInternalServerError, response.Code)
			assert.Contains(t, response.Body.String(), context.Canceled.Error())
		})
	}
}
