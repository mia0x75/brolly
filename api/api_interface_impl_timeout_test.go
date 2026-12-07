package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestListRefreshRespondsAfterOrdinaryWriteTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refreshErr error
		wantStatus int
	}{
		{name: "success", wantStatus: http.StatusOK},
		{name: "failure", refreshErr: errors.New("download failed"), wantStatus: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			refresher := NewMockListRefresher(t)
			refresher.EXPECT().RefreshLists(mock.Anything).RunAndReturn(func(ctx context.Context) error {
				close(started)
				select {
				case <-release:
					return tc.refreshErr
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			router := chi.NewRouter()
			RegisterOpenAPIEndpoints(router, NewOpenAPIInterfaceImpl(nil, nil, refresher, nil, nil))
			server := httptest.NewUnstartedServer(router)
			const ordinaryWriteTimeout = 50 * time.Millisecond
			server.Config.WriteTimeout = ordinaryWriteTimeout
			server.Start()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, err := NewClientWithResponses(server.URL + "/api")
			require.NoError(t, err)
			type result struct {
				response *ListRefreshResponse
				err      error
			}
			completed := make(chan result, 1)
			go func() {
				response, requestErr := client.ListRefreshWithResponse(ctx)
				completed <- result{response: response, err: requestErr}
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("refresh did not start")
			}
			// The refresh stays blocked until the listener's original write deadline has passed.
			select {
			case <-time.After(2 * ordinaryWriteTimeout):
			case <-ctx.Done():
				t.Fatal("request timed out before releasing refresh")
			}
			close(release)
			got := <-completed
			require.NoError(t, got.err, "refresh completed after the ordinary write deadline")
			require.Equal(t, tc.wantStatus, got.response.StatusCode())
			if tc.refreshErr != nil {
				require.Equal(t, tc.refreshErr.Error(), string(got.response.Body))
			}
		})
	}
}

func TestListRefreshMaintenanceDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refresher := NewMockListRefresher(t)
		refresher.EXPECT().RefreshLists(mock.Anything).RunAndReturn(func(ctx context.Context) error {
			if _, ok := ctx.Deadline(); !ok {
				return errors.New("refresh has no deadline")
			}
			<-ctx.Done()

			return ctx.Err()
		})
		impl := NewOpenAPIInterfaceImpl(nil, nil, refresher, nil, nil)
		started := time.Now()
		response, err := impl.ListRefresh(t.Context(), ListRefreshRequestObject{})
		require.NoError(t, err)
		require.Equal(t, ListRefresh500TextResponse(context.DeadlineExceeded.Error()), response)
		const workTimeout = 100 * time.Second
		require.Equal(t, workTimeout, time.Since(started))
	})
}

func TestListRefreshPreservesRequestCancellation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		wantErr  error
		wantTime time.Duration
	}{
		{name: "cancellation", wantErr: context.Canceled},
		{name: "earlier deadline", timeout: time.Second, wantErr: context.DeadlineExceeded, wantTime: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.timeout != 0 {
					var cancelDeadline context.CancelFunc
					ctx, cancelDeadline = context.WithTimeout(ctx, tc.timeout)
					defer cancelDeadline()
				}
				refresher := NewMockListRefresher(t)
				refresher.EXPECT().RefreshLists(mock.Anything).RunAndReturn(func(ctx context.Context) error {
					if tc.timeout == 0 {
						cancel()
					}
					<-ctx.Done()

					return ctx.Err()
				})
				router := chi.NewRouter()
				RegisterOpenAPIEndpoints(router, NewOpenAPIInterfaceImpl(nil, nil, refresher, nil, nil))
				recorder := httptest.NewRecorder()
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/lists/refresh", nil)
				started := time.Now()
				router.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusInternalServerError, recorder.Code)
				require.Equal(t, tc.wantErr.Error(), recorder.Body.String())
				require.Equal(t, tc.wantTime, time.Since(started))
			})
		})
	}
}

type failedDeadlineWriter struct{ *httptest.ResponseRecorder }

func (failedDeadlineWriter) SetWriteDeadline(time.Time) error {
	return errors.New("deadline unavailable")
}

func TestListRefreshWriteDeadlineFailure(t *testing.T) {
	refresher := NewMockListRefresher(t)
	refresher.EXPECT().RefreshLists(mock.Anything).Return(nil).Maybe()
	router := chi.NewRouter()
	RegisterOpenAPIEndpoints(router, NewOpenAPIInterfaceImpl(nil, nil, refresher, nil, nil))
	recorder := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/lists/refresh", nil)
	router.ServeHTTP(failedDeadlineWriter{recorder}, request)
	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	refresher.AssertNotCalled(t, "RefreshLists", mock.Anything)
}
