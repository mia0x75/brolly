package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/log"
	"github.com/stretchr/testify/require"
)

func TestRefreshCommandAllowsServerWorkBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		work      time.Duration
		cancelled bool
		wantError bool
	}{
		{name: "root refresh", args: []string{"refresh"}, work: 11 * time.Second},
		{name: "lists refresh", args: []string{"lists", "refresh"}, work: 11 * time.Second},
		{name: "bounded refresh", args: []string{"lists", "refresh"}, work: 3 * time.Minute, wantError: true},
		{name: "caller cancellation", args: []string{"lists", "refresh"}, work: 11 * time.Second, cancelled: true, wantError: true},
		{name: "ordinary timeout", args: []string{"blocking", "status"}, work: 11 * time.Second, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				saveCommandGlobals(t)
				t.Cleanup(log.SaveSettings(log.Log()))
				original := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = original })
				http.DefaultTransport = managementRoundTrip(func(request *http.Request) (*http.Response, error) {
					select {
					case <-time.After(tc.work):
						return &http.Response{
							StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
							Body: io.NopCloser(strings.NewReader(`{"enabled":true}`)),
						}, nil
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
				})
				command := secureLoginTestCommand(t, &httptest.Server{URL: "https://localhost:4000"},
					loginTestConfig(t, false), "", tc.args...)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				command.SetContext(ctx)
				if tc.cancelled {
					time.AfterFunc(time.Second, cancel)
				}
				start := time.Now()
				err := command.Execute()
				if tc.wantError {
					if tc.cancelled {
						require.ErrorIs(t, err, context.Canceled)
						require.Equal(t, time.Second, time.Since(start))
					} else {
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.LessOrEqual(t, time.Since(start), 2*time.Minute)
					}
				} else {
					require.NoError(t, err)
					require.Equal(t, tc.work, time.Since(start))
				}
			})
		})
	}
}
