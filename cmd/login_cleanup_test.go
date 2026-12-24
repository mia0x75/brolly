package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManagementSessionRevokedAfterCommand(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		logoutStatus int
		cancel       bool
	}{
		{name: "success", status: http.StatusOK, logoutStatus: http.StatusNoContent},
		{name: "command failure", status: http.StatusInternalServerError, logoutStatus: http.StatusNoContent},
		{name: "cancelled caller", status: http.StatusOK, logoutStatus: http.StatusNoContent, cancel: true},
		{name: "logout failure", status: http.StatusOK, logoutStatus: http.StatusServiceUnavailable},
		{name: "both requests fail", status: http.StatusInternalServerError, logoutStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveCommandGlobals(t)
			t.Cleanup(log.SaveSettings(log.Log()))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var logouts atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/login":
					_, _ = io.WriteString(w, `{"token":"MOCK_TOKEN"}`)
				case "/api/logout":
					logouts.Add(1)
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, "Bearer MOCK_TOKEN", r.Header.Get("Authorization"))
					w.WriteHeader(tc.logoutStatus)
				default:
					if tc.cancel {
						cancel()
						<-r.Context().Done()
						// Returning here would let net/http send an implicit 200
						// that can race cancellation and be accepted as a response.
						panic(http.ErrAbortHandler)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"enabled":true}`)
				}
			}))
			defer server.Close()
			command := loginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n",
				"blocking", "status", "--password-stdin")
			command.SetContext(ctx)
			var diagnostics bytes.Buffer
			command.SetErr(&diagnostics)
			leaf, err := command.ExecuteC()
			switch {
			case tc.cancel:
				require.ErrorIs(t, err, context.Canceled)
			case tc.status != http.StatusOK:
				require.ErrorContains(t, err, "500")
			default:
				require.NoError(t, err)
			}
			require.EqualValues(t, 1, logouts.Load())
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/blocking/status", nil)
			require.NoError(t, authorizeAPIRequest(leaf.Context(), request))
			assert.Empty(t, request.Header.Get("Authorization"))
			assert.NotContains(t, diagnostics.String(), "MOCK_TOKEN")
			if tc.logoutStatus != http.StatusNoContent {
				assert.Contains(t, diagnostics.String(), "could not revoke management session")
			}
		})
	}
}

func TestManagementSessionCleanupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		saveCommandGlobals(t)
		t.Cleanup(log.SaveSettings(log.Log()))
		original := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = original })
		logouts := 0
		http.DefaultTransport = managementRoundTrip(func(request *http.Request) (*http.Response, error) {
			body := `{"enabled":true}`
			switch request.URL.Path {
			case "/api/login":
				body = `{"token":"MOCK_TOKEN"}`
			case "/api/logout":
				logouts++
				<-request.Context().Done()

				return nil, request.Context().Err()
			}

			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(bytes.NewBufferString(body)),
			}, nil
		})
		command := secureLoginTestCommand(t, &httptest.Server{URL: "https://localhost:4000"},
			loginTestConfig(t, true), "MOCK_PASSWORD\n", "blocking", "status", "--password-stdin")
		var diagnostics bytes.Buffer
		command.SetErr(&diagnostics)
		start := time.Now()
		require.NoError(t, command.Execute())
		require.Equal(t, 1, logouts)
		assert.Equal(t, apiRequestTimeout, time.Since(start))
		assert.Contains(t, diagnostics.String(), "could not revoke management session")
	})
}
