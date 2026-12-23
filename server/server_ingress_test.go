package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/helpertest/dnstest"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func newIngressTestServer(t *testing.T) *Server {
	t.Helper()
	upstream := &dnstest.MockUDPUpstreamServer{}
	upstream.WithAnswerRR("host.example. 60 IN A 192.0.2.1")
	t.Cleanup(upstream.Close)
	cfg, err := config.WithDefaults[config.Config]()
	require.NoError(t, err)
	cfg.QueryLog.Type = config.QueryLogTypeNone
	cfg.Upstreams.Groups = map[string][]config.Upstream{"default": {upstream.Start()}}
	cfg.RateLimit = config.RateLimit{Enable: true, Rate: 1, Burst: 1, IPv4Prefix: 32, IPv6Prefix: 128}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	bootstrap, err := resolver.NewBootstrap(ctx, &cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bootstrap.Close()) })
	chain, err := createQueryResolver(ctx, &cfg, bootstrap)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		resolver.ForEach(chain, func(r resolver.Resolver) {
			if closer, ok := r.(interface{ Close() error }); ok {
				require.NoError(t, closer.Close())
			}
		})
	})

	return &Server{cfg: &cfg, queryResolver: chain}
}

func TestDoHRefusalsConsumeRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message *dns.Msg
		rcode   int
	}{
		{name: "questionless", message: &dns.Msg{}, rcode: dns.RcodeFormatError},
		{name: "notify", message: new(dns.Msg).SetNotify("host.example."), rcode: dns.RcodeNotImplemented},
		{name: "notify healthcheck", message: new(dns.Msg).SetNotify("healthcheck.brolly."), rcode: dns.RcodeNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIngressTestServer(t)
			message := tc.message.Copy()
			message.SetEdns0(dns.DefaultMsgSize, true)
			wire, err := message.Pack()
			require.NoError(t, err)
			for attempt := range 2 {
				request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/dns-query", bytes.NewReader(wire))
				request.Header.Set(contentTypeHeader, dnsContentType)
				response := httptest.NewRecorder()
				srv.dohPostRequestHandler(response, request)
				if attempt == 1 {
					require.Equal(t, http.StatusTooManyRequests, response.Code)

					continue
				}
				require.Equal(t, http.StatusOK, response.Code)
				reply := new(dns.Msg)
				require.NoError(t, reply.Unpack(response.Body.Bytes()))
				require.Equal(t, tc.rcode, reply.Rcode)
				require.Equal(t, message.Opcode, reply.Opcode)
				require.Equal(t, message.Question, reply.Question)
				require.NotNil(t, reply.IsEdns0())
				require.True(t, reply.IsEdns0().Do())
				require.LessOrEqual(t, response.Body.Len(), len(wire))
			}
		})
	}
}

func TestNativeQuestionlessQueryReachesRateLimit(t *testing.T) {
	for _, network := range []string{networkUDP, networkTCP} {
		t.Run(network, func(t *testing.T) {
			srv := newIngressTestServer(t)
			listener, err := createDNSServer(t.Context(), network, "127.0.0.1:0", nil, listenerOptions{})
			require.NoError(t, err)
			srv.dnsServers = []*dns.Server{listener}
			srv.registerDNSHandlers(t.Context())
			started := make(chan struct{})
			listener.NotifyStartedFunc = func() { close(started) }
			done := make(chan error, 1)
			go func() { done <- listener.ListenAndServe() }()
			t.Cleanup(func() {
				require.NoError(t, listener.Shutdown())
				require.NoError(t, <-done)
			})
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("DNS listener did not start")
			}
			var address string
			if listener.PacketConn != nil {
				address = listener.PacketConn.LocalAddr().String()
			} else {
				address = listener.Listener.Addr().String()
			}
			client := &dns.Client{Net: network, Timeout: 100 * time.Millisecond}
			query := &dns.Msg{}
			reply, _, err := client.ExchangeContext(t.Context(), query, address)
			require.NoError(t, err)
			require.Equal(t, dns.RcodeFormatError, reply.Rcode)
			reply, _, err = client.ExchangeContext(t.Context(), query, address)
			require.Error(t, err, "an exhausted client must receive no DNS reply")
			require.Nil(t, reply)
		})
	}
}

func TestNotifyCannotUseProbeException(t *testing.T) {
	srv := newIngressTestServer(t)
	message := new(dns.Msg).SetNotify("healthcheck.brolly.")
	response, err := srv.resolve(t.Context(), &model.Request{Req: message, ClientIP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	require.Equal(t, dns.RcodeNotImplemented, response.Res.Rcode)
	require.Equal(t, dns.OpcodeNotify, response.Res.Opcode)
}

func TestServerRejectsQuestionCounts(t *testing.T) {
	for _, count := range []int{0, 2} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			srv := newIngressTestServer(t)
			msg := new(dns.Msg).SetQuestion("host.example.", dns.TypeA)
			msg.Question = make([]dns.Question, count)
			for i := range msg.Question {
				msg.Question[i] = dns.Question{Name: "host.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET}
			}
			res, err := srv.resolve(t.Context(), &model.Request{Req: msg})
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Equal(t, dns.RcodeFormatError, res.Res.Rcode)
		})
	}
}

func TestDoHNativeHeaderRefusals(t *testing.T) {
	for _, tc := range []struct {
		name          string
		header        dns.Header
		status, rcode int
	}{
		{"two questions", dns.Header{Qdcount: 2}, http.StatusOK, dns.RcodeFormatError},
		{"no questions", dns.Header{}, http.StatusOK, dns.RcodeFormatError},
		{"answers", dns.Header{Qdcount: 1, Ancount: 2}, http.StatusOK, dns.RcodeFormatError},
		{"authority", dns.Header{Qdcount: 1, Nscount: 2}, http.StatusOK, dns.RcodeFormatError},
		{"additional", dns.Header{Qdcount: 1, Arcount: 3}, http.StatusOK, dns.RcodeFormatError},
		{"unsupported opcode", dns.Header{Bits: dns.OpcodeUpdate << 11, Qdcount: 1}, http.StatusOK, dns.RcodeNotImplemented},
		{"response", dns.Header{Bits: 1 << 15, Qdcount: 1}, http.StatusBadRequest, 0},
		{"announced missing question", dns.Header{Qdcount: 1}, http.StatusOK, dns.RcodeFormatError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tc.header.Id = 1234
			require.NoError(t, binary.Write(&buf, binary.BigEndian, tc.header))
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(method, func(t *testing.T) {
					srv := newIngressTestServer(t)
					raw := buf.Bytes()
					req := httptest.NewRequestWithContext(t.Context(), method, "/dns-query?dns="+base64.RawURLEncoding.EncodeToString(raw), bytes.NewReader(raw))
					req.Header.Set(contentTypeHeader, dnsContentType)
					rec := httptest.NewRecorder()
					if method == http.MethodGet {
						srv.dohGetRequestHandler(rec, req)
					} else {
						srv.dohPostRequestHandler(rec, req)
					}
					require.Equal(t, tc.status, rec.Code)
					if tc.status != http.StatusOK {
						return
					}
					reply := new(dns.Msg)
					require.NoError(t, reply.Unpack(rec.Body.Bytes()))
					require.Equal(t, 12, rec.Body.Len())
					require.Equal(t, tc.rcode, reply.Rcode)
					require.Equal(t, tc.header.Id, reply.Id)
					require.True(t, reply.Response)
					require.Equal(t, dnsContentType, rec.Header().Get(contentTypeHeader))
					require.Equal(t, "private, max-age=0", rec.Header().Get(cacheControlHeader))
				})
			}
		})
	}
}
