package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestBlockingControlValidatesRawQuery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		query    string
		status   int
		duration time.Duration
		groups   []string
	}{
		{name: "invalid duration escape", query: "duration=5m%ZZ&groups=ads", status: http.StatusBadRequest},
		{name: "invalid group escape", query: "duration=5m&groups=ads%ZZ", status: http.StatusBadRequest},
		{name: "unescaped semicolon", query: "duration=5m;groups=ads", status: http.StatusBadRequest},
		{name: "invalid unrelated parameter", query: "duration=5m&extra=%ZZ", status: http.StatusBadRequest},
		{name: "valid defaults", status: http.StatusOK},
		{name: "valid duration", query: "duration=5m", status: http.StatusOK, duration: 5 * time.Minute},
		{
			name: "encoded group punctuation", query: "duration=5m&groups=ads%3Btracking",
			status: http.StatusOK, duration: 5 * time.Minute, groups: []string{"ads;tracking"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			control := NewMockBlockingControl(t)
			if tc.status == http.StatusOK {
				control.EXPECT().DisableBlocking(mock.Anything, tc.duration, tc.groups).Return(nil).Once()
			}
			router := chi.NewRouter()
			RegisterOpenAPIEndpoints(router, NewOpenAPIInterfaceImpl(control, nil, nil, nil, nil))
			response := httptest.NewRecorder()
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/blocking/disable?"+tc.query, nil)
			router.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code)
			if tc.status == http.StatusBadRequest {
				control.AssertNotCalled(t, "DisableBlocking", mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}
