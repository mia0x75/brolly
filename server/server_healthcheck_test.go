package server

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDoHHealthcheckUsesResolverChainWithoutUpstream(t *testing.T) {
	t.Parallel()
	for _, encrypted := range []bool{false, true} {
		name := "HTTP"
		if encrypted {
			name = "HTTPS"
		}
		t.Run(name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(method, func(t *testing.T) {
					cfg, err := config.WithDefaults[config.Config]()
					require.NoError(t, err)
					cfg.Ports.DOHPath = "/health-dns"
					upstream := NewMockChainedResolver(t)
					upstream.On("Resolve", mock.Anything, mock.Anything).
						Return((*model.Response)(nil), errors.New("upstream unavailable")).Maybe()
					healthCheck := resolver.NewHealthCheckResolver()
					healthCheck.Next(upstream)
					srv := &Server{cfg: &cfg, queryResolver: healthCheck}
					router := chi.NewRouter()
					srv.registerDoHEndpoints(router, &cfg)
					var listener *httptest.Server
					if encrypted {
						listener = httptest.NewTLSServer(router)
					} else {
						listener = httptest.NewServer(router)
					}
					t.Cleanup(listener.Close)
					query := new(dns.Msg).SetQuestion("HeAlThChEcK.Brolly.", dns.TypeAAAA)
					query.SetEdns0(1232, true)
					wire, err := query.Pack()
					require.NoError(t, err)
					target := listener.URL + cfg.Ports.DOHPath
					if method == http.MethodGet {
						target += "?dns=" + base64.RawURLEncoding.EncodeToString(wire)
					}
					request, err := http.NewRequestWithContext(t.Context(), method, target, bytes.NewReader(wire))
					require.NoError(t, err)
					request.Header.Set(contentTypeHeader, dnsContentType)
					response, err := listener.Client().Do(request)
					require.NoError(t, err)
					defer response.Body.Close()
					require.Equal(t, http.StatusOK, response.StatusCode)
					body, err := io.ReadAll(response.Body)
					require.NoError(t, err)
					reply := new(dns.Msg)
					require.NoError(t, reply.Unpack(body))
					require.True(t, reply.Response)
					require.Equal(t, query.Id, reply.Id)
					require.Equal(t, query.Question, reply.Question)
					require.Equal(t, dns.RcodeSuccess, reply.Rcode)
					require.Empty(t, reply.Answer)
					require.NotNil(t, reply.IsEdns0())
					require.Equal(t, uint16(dns.DefaultMsgSize), reply.IsEdns0().UDPSize())
					require.True(t, reply.IsEdns0().Do())
					upstream.AssertNotCalled(t, "Resolve", mock.Anything, mock.Anything)
				})
			}
		})
	}
}

func TestRateLimitedDoHHealthcheckDoesNotUseLoopbackProbeException(t *testing.T) {
	t.Parallel()
	cfg := config.RateLimit{Enable: true, Rate: 1, Burst: 1, IPv4Prefix: 32, IPv6Prefix: 128}
	chain := resolver.Chain(
		resolver.NewProbeResolver(cfg),
		resolver.NewRateLimitingResolver(t.Context(), cfg),
		resolver.NewHealthCheckResolver(),
		resolver.NewNoOpResolver(),
	)

	for i := range 2 {
		ctx, request := newHTTPRequest(t.Context(), net.IPv4(127, 0, 0, 1), "", new(dns.Msg).SetQuestion("healthcheck.brolly.", dns.TypeA))
		response, err := chain.Resolve(ctx, request)
		require.True(t, request.FromHTTP)
		if i == 1 {
			require.Nil(t, response)
			require.ErrorIs(t, err, model.ErrRateLimited)

			continue
		}
		require.NoError(t, err)
		require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
	}
}

func TestDoHHealthcheckStillRejectsInvalidQueries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		edit func(*dns.Msg)
	}{
		{name: "response", edit: func(m *dns.Msg) { m.Response = true }},
		{name: "notify", edit: func(m *dns.Msg) { m.Opcode = dns.OpcodeNotify }},
		{name: "multiple questions", edit: func(m *dns.Msg) { m.Question = append(m.Question, m.Question[0]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIngressTestServer(t)
			message := new(dns.Msg).SetQuestion("healthcheck.brolly.", dns.TypeA)
			tc.edit(message)
			wire, err := message.Pack()
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/dns-query", bytes.NewReader(wire))
			request.Header.Set(contentTypeHeader, dnsContentType)
			response := httptest.NewRecorder()
			srv.dohPostRequestHandler(response, request)
			if tc.name != "response" {
				require.Equal(t, http.StatusOK, response.Code)
				reply := new(dns.Msg)
				require.NoError(t, reply.Unpack(response.Body.Bytes()))
				if tc.name == "notify" {
					require.Equal(t, dns.RcodeNotImplemented, reply.Rcode)
					require.Equal(t, message.Question, reply.Question)
				} else {
					require.Equal(t, dns.RcodeFormatError, reply.Rcode)
					require.Empty(t, reply.Question)
				}
			} else {
				require.Equal(t, http.StatusBadRequest, response.Code)
			}
		})
	}
}
