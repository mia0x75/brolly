package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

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
