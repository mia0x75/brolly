package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestQueryValidatesInputBeforeResolving(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		query  string
		status int
	}{
		{name: "empty", status: http.StatusBadRequest},
		{name: "empty label", query: "bad..example", status: http.StatusBadRequest},
		{name: "label too long", query: strings.Repeat("a", 64) + ".example", status: http.StatusBadRequest},
		{name: "wire name too long", query: strings.Repeat(strings.Repeat("a", 63)+".", 4), status: http.StatusBadRequest},
		{name: "root", query: ".", status: http.StatusOK},
		{name: "service name", query: "_dns._udp.example", status: http.StatusOK},
		{name: "long valid name", query: strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("b", 61), status: http.StatusOK},
		{name: "escaped valid name", query: strings.Repeat(strings.Repeat(`\097`, 63)+".", 3) + strings.Repeat("b", 61), status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := newAPIRoundTrip(t)
			if tc.status == http.StatusOK {
				rt.querier.On("Query", mock.Anything, mock.Anything, mock.Anything, dns.Fqdn(tc.query), dns.Type(dns.TypeA)).
					Return(&model.Response{Res: &dns.Msg{}}, nil).Once()
			} else {
				rt.querier.On("Query", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return(&model.Response{Res: &dns.Msg{}}, nil).Maybe()
			}
			resp, err := rt.client.QueryWithResponse(t.Context(), QueryJSONRequestBody{Query: tc.query, Type: "A"})
			require.NoError(t, err)
			require.Equal(t, tc.status, resp.StatusCode())
			if tc.status == http.StatusBadRequest {
				rt.querier.AssertNotCalled(t, "Query", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}

func TestQueryBoundsRequestBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		padding string
		chunked bool
		status  int
	}{
		{name: "at limit", padding: strings.Repeat(" ", 4096-30), status: http.StatusOK},
		{name: "over limit", padding: strings.Repeat(" ", 4097-30), status: http.StatusRequestEntityTooLarge},
		{name: "unknown length", padding: strings.Repeat(" ", 4097-30), chunked: true, status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			querier := NewMockQuerier(t)
			querier.On("Query", mock.Anything, mock.Anything, mock.Anything, "example.", dns.Type(dns.TypeA)).
				Return(&model.Response{Res: &dns.Msg{}}, nil).Maybe()
			router := chi.NewRouter()
			RegisterOpenAPIEndpoints(router, NewOpenAPIInterfaceImpl(nil, querier, nil, nil, nil))
			body := `{"query":"example","type":"A"}` + tc.padding
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/query", strings.NewReader(body))
			if tc.chunked {
				req.ContentLength = -1
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code)
			if tc.status == http.StatusRequestEntityTooLarge {
				querier.AssertNotCalled(t, "Query", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}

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
