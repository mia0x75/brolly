package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/go-chi/chi/v5"
	"github.com/mia0x75/brolly/api"
	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestManagementVersion(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	service := newAuthService(&config.Config{Auth: config.Auth{Username: "admin", PasswordHash: hash}})
	router, err := createAdminRouter(nil, nil, nil, &config.Config{})
	require.NoError(t, err)
	router.Post("/api/login", service.login)
	handler := service.middleware(router)
	require.Equal(t, http.StatusUnauthorized, authTestRequest(handler, http.MethodGet, "/api/version", "").Code)
	login := authTestSignIn(t, handler, authTestPassword)
	cookie := authTestBrowserSignIn(t, handler)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/version", nil)
	request.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	original := util.Version
	t.Cleanup(func() { util.Version = original })
	for _, tc := range []struct {
		name, version, want string
	}{
		{"release", "v1.2.3", `{"version":"v1.2.3"}`},
		{"development commit", "abc1234", `{"version":"abc1234"}`},
		{"undefined build", "undefined", `{"version":"dev"}`},
		{"empty build", "", `{"version":"dev"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			util.Version = tc.version
			response := authTestRequest(handler, http.MethodGet, "/api/version", login.Token)
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, "application/json", response.Header().Get(contentTypeHeader))
			require.Equal(t, "no-store", response.Header().Get(cacheControlHeader))
			require.JSONEq(t, tc.want, response.Body.String())
		})
	}
}

func TestDashboardConfig(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	for _, scale := range []string{"sqrt", "linear", "symlog"} {
		t.Run(scale, func(t *testing.T) {
			cfg := &config.Config{
				Auth:       config.Auth{Username: "admin", PasswordHash: hash},
				Statistics: config.Statistics{ScaleAlgo: scale},
			}
			service := newAuthService(cfg)
			router, err := createAdminRouter(nil, nil, nil, cfg)
			require.NoError(t, err)
			router.Post("/api/login", service.login)
			handler := service.middleware(router)
			const path = "/api/dashboard/config"
			require.Equal(t, http.StatusUnauthorized, authTestRequest(handler, http.MethodGet, path, "").Code)
			login := authTestSignIn(t, handler, authTestPassword)
			cookie := authTestBrowserSignIn(t, handler)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			request.AddCookie(cookie)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code)
			response := authTestRequest(handler, http.MethodGet, path, login.Token)
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, "application/json", response.Header().Get(contentTypeHeader))
			require.Equal(t, "no-store", response.Header().Get(cacheControlHeader))
			require.JSONEq(t, fmt.Sprintf(`{"scaleAlgo":%q}`, scale), response.Body.String())
		})
	}
}

func TestDoHRejectsNonQueries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		edit func(*dns.Msg)
	}{
		{"update", func(m *dns.Msg) {
			m.SetUpdate("example.")
			m.Insert([]dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(192, 0, 2, 1)}})
		}},
		{"response", func(m *dns.Msg) { m.Response = true }},
		{"notify", func(m *dns.Msg) { m.Opcode = dns.OpcodeNotify }},
		{"no questions", func(m *dns.Msg) { m.Question = nil }},
		{"multiple questions", func(m *dns.Msg) { m.Question = append(m.Question, m.Question[0]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := new(dns.Msg).SetQuestion("host.example.", dns.TypeA)
			tc.edit(query)
			raw, err := query.Pack()
			require.NoError(t, err)
			upstream := NewMockChainedResolver(t)
			srv := &Server{cfg: &config.Config{}, queryResolver: resolver.Chain(resolver.NewQueryCheckResolver(), upstream)}
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(method, func(t *testing.T) {
					request := httptest.NewRequestWithContext(t.Context(), method,
						"/dns-query?dns="+base64.RawURLEncoding.EncodeToString(raw), bytes.NewReader(raw))
					request.Header.Set(contentTypeHeader, dnsContentType)
					recorder := httptest.NewRecorder()
					if method == http.MethodGet {
						srv.dohGetRequestHandler(recorder, request)
					} else {
						srv.dohPostRequestHandler(recorder, request)
					}
					want := http.StatusOK
					if tc.name == "response" {
						want = http.StatusBadRequest
					}
					require.Equal(t, want, recorder.Code)
				})
			}
			upstream.AssertNotCalled(t, "Resolve", mock.Anything, mock.Anything)
		})
	}
}

func TestDoHClientIDLimit(t *testing.T) {
	t.Parallel()
	query, err := new(dns.Msg).SetQuestion("host.example.", dns.TypeA).Pack()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, path, host string
	}{
		{"oversized path", "/dns-query/" + strings.Repeat("x", 900*1024), "example.test"},
		{"oversized host ID", "/dns-query", "id-" + strings.Repeat("x", maxClientIDLength+1) + ".example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := NewMockChainedResolver(t)
			srv := &Server{queryResolver: upstream}
			router := chi.NewRouter()
			srv.registerDoHEndpoints(router, &config.Config{Ports: config.Ports{DOHPath: "/dns-query"}})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, bytes.NewReader(query))
			req.Host = tc.host
			req.Header.Set(contentTypeHeader, dnsContentType)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			upstream.AssertNotCalled(t, "Resolve", mock.Anything, mock.Anything)
		})
	}
}

func TestHTTPClientIDOwnsBoundedStorage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path, host, want string
	}{
		{"maximum path", "/dns-query/" + strings.Repeat("x", maxClientIDLength), "example.test", strings.Repeat("x", maxClientIDLength)},
		{"short host prefix", "/dns-query", "id-client." + strings.Repeat("x", 900*1024), "client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := chi.NewRouter()
			var request *model.Request
			var parseErr error
			var source string
			handler := func(w http.ResponseWriter, r *http.Request) {
				source = chi.URLParam(r, "clientID")
				if source == "" {
					source = extractClientIDFromHost(r.Host)
				}
				_, request, parseErr = newRequestFromHTTP(r.Context(), r, new(dns.Msg))
				w.WriteHeader(http.StatusOK)
			}
			router.Get("/dns-query", handler)
			router.Get("/dns-query/{clientID}", handler)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			req.Host = tc.host
			router.ServeHTTP(httptest.NewRecorder(), req)
			require.NoError(t, parseErr)
			require.Equal(t, tc.want, request.RequestClientID)
			require.True(t, request.FromHTTP)
			require.NotSame(t, unsafe.StringData(source), unsafe.StringData(request.RequestClientID))
		})
	}
}

func TestAPIQueryNormalizesAbsoluteTargetClientID(t *testing.T) {
	t.Parallel()
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, request *model.Request) (*model.Response, error) {
			return &model.Response{
				Res:   new(dns.Msg).SetReply(request.Req),
				RType: model.ResponseTypeRESOLVED, Reason: request.RequestClientID,
			}, nil
		},
	).Twice()
	srv := &Server{cfg: &config.Config{Upstreams: config.Upstreams{Timeout: config.Duration(time.Second)}}, queryResolver: upstream}
	router := chi.NewRouter()
	api.RegisterOpenAPIEndpoints(router, api.NewOpenAPIInterfaceImpl(nil, srv, nil, nil, nil))
	ts := httptest.NewServer(router)
	t.Cleanup(ts.Close)
	for _, tc := range []struct {
		name, target, host string
		status             int
	}{
		{"ASCII host", "/api/query", "id-ab.example.test", http.StatusOK},
		{"invalid host header", "/api/query", "id-a\xffb.example.test", http.StatusBadRequest},
		{"escaped absolute host", "http://id-a%FFb.example.test/api/query", "example.test", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ts.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
			const body = `{"query":"host.example.","type":"A"}`
			_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", tc.target, tc.host, len(body), body)
			require.NoError(t, err)
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			defer response.Body.Close()
			require.Equal(t, tc.status, response.StatusCode)
			if tc.status == http.StatusOK {
				var result api.ApiQueryResult
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				require.Equal(t, "ab", result.Reason)
			} else {
				_, err = io.Copy(io.Discard, response.Body)
				require.NoError(t, err)
			}
		})
	}
}

func TestDoHResponsesKeepClientPoliciesPrivate(t *testing.T) {
	t.Parallel()
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, request *model.Request) (*model.Response, error) {
			answer := new(dns.Msg).SetReply(request.Req)
			ip := net.IPv4(192, 0, 2, 10)
			if request.ClientIP.Equal(net.ParseIP("192.0.2.2")) {
				ip = net.IPv4zero
			}
			answer.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: ip}}

			return &model.Response{Res: answer}, nil
		},
	).Twice()
	srv := &Server{cfg: &config.Config{Upstreams: config.Upstreams{Timeout: config.Duration(time.Second)}}, queryResolver: upstream}
	query, err := new(dns.Msg).SetQuestion("host.example.", dns.TypeA).Pack()
	require.NoError(t, err)
	url := "/dns-query?dns=" + base64.RawURLEncoding.EncodeToString(query)
	for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		req.RemoteAddr = net.JoinHostPort(ip, "1234")
		rec := httptest.NewRecorder()
		srv.dohGetRequestHandler(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "private, max-age=60", rec.Header().Get(cacheControlHeader))
		answer := new(dns.Msg)
		require.NoError(t, answer.Unpack(rec.Body.Bytes()))
		require.Len(t, answer.Answer, 1)
		require.Equal(t, ip == "192.0.2.2", answer.Answer[0].(*dns.A).A.Equal(net.IPv4zero))
	}
}

func TestGetSmallestTTLFromAnswer(t *testing.T) {
	tests := []struct {
		name string
		ttls []uint32
		want uint32
	}{
		{"empty answer", nil, 0},
		{"single zero", []uint32{0}, 0},
		{"zero first", []uint32{0, 60}, 0},
		{"zero last", []uint32{60, 0}, 0},
		{"zero in middle", []uint32{60, 0, 30}, 0},
		{"positive", []uint32{60, 30, 120}, 30},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := new(dns.Msg)
			for i, ttl := range tt.ttls {
				msg.Answer = append(msg.Answer, &dns.A{
					Hdr: dns.RR_Header{
						Name:   fmt.Sprintf("r%d.example.", i),
						Rrtype: dns.TypeA,
						Class:  dns.ClassINET,
						Ttl:    ttl,
					},
					A: net.ParseIP("192.0.2.1"),
				})
			}

			if got := getSmallestTTLFromAnswer(msg); got != tt.want {
				t.Fatalf("got %d, want %d", got, tt.want)
			}
		})
	}
}
