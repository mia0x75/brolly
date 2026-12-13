package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/querylog"
	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestRefreshStatsWithoutStorage(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	response := httptest.NewRecorder()
	handleRefreshStats(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/stats/refresh", nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Contains(t, response.Body.String(), "statistics unavailable")
}

func TestQueryLogsPreserveSlowDuration(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	writer, err := querylog.NewAsyncLogWriter(t.Context(), filepath.Join(t.TempDir(), "duration.db"),
		config.QueryLogRetention{}, time.Hour, 100)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	writer.Write(&querylog.LogEntry{
		Start: time.Now(), QuestionName: "slow.example", QuestionType: "A",
		ResponseType: "RESOLVED", DurationMs: 100_000,
	})
	require.NoError(t, writer.Close())
	response := httptest.NewRecorder()
	handleQueryLogs(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/logs/query", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var payload struct {
		Items []struct {
			DurationMs uint64 `json:"durationMs"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
	require.Len(t, payload.Items, 1)
	require.Equal(t, uint64(100_000), payload.Items[0].DurationMs)
	global, err := storage.GetGlobalStats(storage.GranularityAllTime, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(100_000), global.AverageResponseMs())

	response = httptest.NewRecorder()
	handleHourlyTrend(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/stats/hourly_trend?range=1h", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var trend []struct {
		Total          uint64 `json:"total"`
		AverageLatency uint64 `json:"avgResponseMs"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &trend))
	var averages []uint64
	for _, entry := range trend {
		if entry.Total > 0 {
			averages = append(averages, entry.AverageLatency)
		}
	}
	require.Equal(t, []uint64{100_000}, averages)
}

func TestQueryLogsRejectInvalidCursor(t *testing.T) {
	for _, cursor := range []string{"abc", "9223372036854775808", "1.5"} {
		t.Run(cursor, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/logs/query?cursor="+cursor, nil)
			handleQueryLogs(response, request)
			require.Equal(t, http.StatusBadRequest, response.Code)
			require.JSONEq(t, `{"error":"invalid query log cursor"}`, response.Body.String())
		})
	}
}
