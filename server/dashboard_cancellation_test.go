package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCancelledTopRequestDoesNotStartStorage(t *testing.T) {
	_, started, _ := blockingDashboardMetrics(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/?range=1h", nil)
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleTopDomains(response, request)
	}()
	select {
	case <-done:
		require.Equal(t, http.StatusInternalServerError, response.Code)
	case <-started:
		t.Fatal("already cancelled request started storage work")
	case <-time.After(time.Second):
		t.Fatal("already cancelled request did not return")
	}
}

func TestTopRequestCancellationPreservesSharedBuild(t *testing.T) {
	_, started, release := blockingDashboardMetrics(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		handleTopClients(first, httptest.NewRequestWithContext(ctx, http.MethodGet, "/?range=1h", nil))
	}()
	waitDashboardBuild(t, started)
	live := httptest.NewRecorder()
	liveDone := make(chan struct{})
	go func() {
		defer close(liveDone)
		handleTopClients(live, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?range=1h", nil))
	}()
	cancel()
	select {
	case <-firstDone:
		require.Equal(t, http.StatusInternalServerError, first.Code)
	case <-time.After(time.Second):
		t.Fatal("cancelled cold request waited for shared storage build")
	}
	release()
	waitDashboardBuild(t, liveDone)
	require.Equal(t, http.StatusOK, live.Code)
}
