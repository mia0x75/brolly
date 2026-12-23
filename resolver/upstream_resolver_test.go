package resolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/log"
	. "github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// dohTestURL is the upstream URL for DoH specs that answer at the transport
// layer, where nothing ever dials it.
const dohTestURL = "https://example.com/dns-query"

func TestDoHAgeAppliedToDNSRecordTTLs(t *testing.T) {
	query := new(dns.Msg).SetQuestion("age.example.", dns.TypeA)
	reply := new(dns.Msg).SetReply(query)
	reply.Id = 0
	reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{
		Name: "age.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30,
	}, A: net.IPv4(192, 0, 2, 1)}}
	reply.Ns = []dns.RR{&dns.NS{Hdr: dns.RR_Header{
		Name: "age.example.", Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: 30,
	}, Ns: "ns.example."}}
	reply.Extra = []dns.RR{&dns.MX{Hdr: dns.RR_Header{
		Name: "age.example.", Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: 30,
	}, Mx: "mail.example.", Preference: 10}}
	reply.SetEdns0(1232, true)
	opt := reply.IsEdns0()
	optTTL := opt.Hdr.Ttl
	packed, err := reply.Pack()
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		age  string
		want uint32
	}{
		{name: "partially aged", age: "20", want: 10},
		{name: "expired", age: "30", want: 0},
		{name: "age exceeds TTL", age: "40", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &httpUpstreamClient{client: &http.Client{Transport: roundTripFunc(
				func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{dnsContentType}, "Age": []string{tc.age}},
						Body:       io.NopCloser(bytes.NewReader(packed)),
						Request:    req,
					}, nil
				},
			)}}
			response, _, err := client.callExternal(t.Context(), query, dohTestURL)
			require.NoError(t, err)
			for _, section := range [][]dns.RR{response.Answer, response.Ns, response.Extra[:1]} {
				require.Equal(t, tc.want, section[0].Header().Ttl)
			}
			require.Equal(t, optTTL, response.IsEdns0().Hdr.Ttl)
		})
	}
}

func TestSentToZeroPrefixUsesUpstreamFamily(t *testing.T) {
	for _, tc := range []struct {
		name     string
		upstream net.IP
		family   uint16
		address  string
	}{
		{name: "IPv4", upstream: net.ParseIP("192.0.2.1"), family: ecsFamilyIPv4, address: "0.0.0.0"},
		{name: "IPv6", upstream: net.ParseIP("2001:db8::1"), family: ecsFamilyIPv6, address: "::"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := new(dns.Msg).SetQuestion("example.com.", dns.TypeA)
			query.SetEdns0(1232, false)
			util.SetEdns0Option(query, &dns.EDNS0_SUBNET{
				Code: dns.EDNS0SUBNET, Family: ecsFamilyIPv6, SourceNetmask: 0, Address: net.ParseIP("2001:db8::1"),
			})

			sent := sentTo(query, tc.upstream)
			require.NotSame(t, query, sent)
			option := util.GetEdns0Option[*dns.EDNS0_SUBNET](sent)
			require.NotNil(t, option)
			require.Equal(t, tc.family, option.Family)
			require.Equal(t, uint8(0), option.SourceNetmask)
			require.Equal(t, tc.address, option.Address.String())
			require.Equal(t, net.ParseIP("2001:db8::1"), util.GetEdns0Option[*dns.EDNS0_SUBNET](query).Address)
		})
	}
}

func TestValidUpstreamResponseRejectsDifferentECSSubnet(t *testing.T) {
	query := new(dns.Msg).SetQuestion("example.com.", dns.TypeA)
	query.Id = 7
	query.SetEdns0(1232, false)
	util.SetEdns0Option(query, &dns.EDNS0_SUBNET{
		Code: dns.EDNS0SUBNET, Family: ecsFamilyIPv4, SourceNetmask: 24,
		Address: net.IPv4(192, 0, 2, 0).To4(),
	})
	reply := new(dns.Msg).SetReply(query)
	reply.Extra = nil
	reply.SetEdns0(1232, false)
	util.SetEdns0Option(reply, &dns.EDNS0_SUBNET{
		Code: dns.EDNS0SUBNET, Family: ecsFamilyIPv4, SourceNetmask: 24,
		Address: net.IPv4(198, 51, 100, 0).To4(),
	})

	require.False(t, validUpstreamResponse(query, reply))
}

func TestDoHAgeRejectsMalformedHeader(t *testing.T) {
	query := new(dns.Msg).SetQuestion("age.example.", dns.TypeA)
	reply := new(dns.Msg).SetReply(query)
	reply.Id = 0
	reply.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{
		Name: "age.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 30,
	}, A: net.IPv4(192, 0, 2, 1)}}
	packed, err := reply.Pack()
	require.NoError(t, err)
	client := &httpUpstreamClient{client: &http.Client{Transport: roundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{dnsContentType}, "Age": []string{"invalid"}},
				Body:       io.NopCloser(bytes.NewReader(packed)),
				Request:    req,
			}, nil
		},
	)}}
	_, _, err = client.callExternal(t.Context(), query, dohTestURL)
	require.ErrorContains(t, err, "invalid HTTP Age")
}

func TestDoHCredentialSuccessDiagnostics(t *testing.T) {
	const query = "token=MOCK_TOKEN&key=MOCK_KEY"
	upstream, err := config.ParseUpstream("https://dns.example/dns-query?" + query)
	require.NoError(t, err)
	upstream.IPs = []net.IP{net.ParseIP("192.0.2.1")}
	cfg := newUpstreamConfig(upstream, config.Upstreams{Timeout: config.Duration(time.Second)})
	sut := newUpstreamResolverUnchecked(cfg, &Bootstrap{})
	t.Cleanup(func() { require.NoError(t, sut.Close()) })
	request := newRequest("host.example.", dns.Type(dns.TypeA))
	reply := new(dns.Msg).SetReply(request.Req)
	reply.Id = 0
	packed, err := reply.Pack()
	require.NoError(t, err)
	sut.upstreamClient.(*httpUpstreamClient).client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, query, req.URL.RawQuery)
		require.Equal(t, "/dns-query", req.URL.Path)
		require.Equal(t, "dns.example", req.Host)

		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{dnsContentType}},
			Body:       io.NopCloser(bytes.NewReader(packed)),
		}, nil
	})
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, _ := log.NewCtx(t.Context(), logger)
	cfg.LogConfig(logger)
	group := config.NewUpstreamGroup("default", cfg.Upstreams, []config.Upstream{upstream})
	group.LogConfig(logger)
	lookup := config.ClientLookup{Upstream: upstream}
	lookup.LogConfig(logger)
	conditional := config.ConditionalUpstream{Mapping: config.ConditionalUpstreamMapping{
		Upstreams: map[string][]config.Upstream{"example": {upstream}},
	}}
	conditional.LogConfig(logger)
	response, err := sut.Resolve(ctx, request)
	require.NoError(t, err)
	require.Contains(t, response.Reason, "dns.example/dns-query")
	require.Contains(t, output.String(), "received response from upstream")
	queryLogger := QueryLoggingResolver{configurable: withConfig(&config.QueryLog{
		Fields: []config.QueryLogField{config.QueryLogFieldResponseReason},
	})}
	entry := queryLogger.createLogEntry(request, response, time.Now(), 0, true)
	for _, tc := range []struct{ name, value string }{
		{name: "response reason", value: response.Reason},
		{name: "logs", value: output.String()},
		{name: "resolver description", value: sut.String()},
		{name: "query log entry", value: entry.ResponseReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotContains(t, tc.value, "MOCK_TOKEN")
			require.NotContains(t, tc.value, "MOCK_KEY")
		})
	}
	require.Equal(t, "/dns-query?"+query, sut.Upstream().Path)
}

func TestDoHCredentialClientErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint string
		location string
	}{
		{name: "network", endpoint: "https://192.0.2.1/dns-query?token=MOCK_TOKEN"},
		{name: "invalid request", endpoint: "https://192.0.2.1/%zz?token=MOCK_TOKEN"},
		{name: "redirect", endpoint: "https://192.0.2.1/dns-query?token=MOCK_TOKEN", location: "http://dns.example/dns-query?token=MOCK_REDIRECT_TOKEN"},
		{name: "invalid redirect", endpoint: "https://192.0.2.1/dns-query?token=MOCK_TOKEN", location: "https://dns.example/%zz?token=MOCK_REDIRECT_TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := createUpstreamClient(upstreamConfig{Net: config.NetProtocolHttps}).(*httpUpstreamClient)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			client.client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				if tc.location != "" {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{tc.location}},
						Body:       http.NoBody,
					}, nil
				}

				return nil, context.DeadlineExceeded
			})
			_, _, err := client.callExternal(t.Context(), new(dns.Msg).SetQuestion("host.example.", dns.TypeA), tc.endpoint)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "MOCK_TOKEN")
			require.NotContains(t, err.Error(), "MOCK_REDIRECT_TOKEN")
			var urlErr *url.Error
			require.ErrorAs(t, err, &urlErr)
			if tc.name == "network" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.True(t, isTimeout(err))
			}
		})
	}
}

func TestDoHCredentialRetryDiagnostics(t *testing.T) {
	upstream, err := config.ParseUpstream("https://dns.example/dns-query?token=MOCK_TOKEN")
	require.NoError(t, err)
	upstream.IPs = []net.IP{net.ParseIP("192.0.2.1")}
	cfg := newUpstreamConfig(upstream, config.Upstreams{Timeout: config.Duration(time.Second)})
	sut := newUpstreamResolverUnchecked(cfg, &Bootstrap{})
	t.Cleanup(func() { require.NoError(t, sut.Close()) })
	calls := 0
	sut.upstreamClient.(*httpUpstreamClient).client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "token=MOCK_TOKEN", req.URL.RawQuery)

		return nil, &net.OpError{Op: "read", Net: "tcp", Err: context.DeadlineExceeded}
	})
	var output bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, _ := log.NewCtx(t.Context(), logger)
	_, err = sut.Resolve(ctx, newRequest("host.example.", dns.Type(dns.TypeA)))
	require.Error(t, err)
	require.Equal(t, retryAttempts, calls)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var networkErr *net.OpError
	require.ErrorAs(t, err, &networkErr)
	require.Contains(t, output.String(), "retrying...")
	for _, tc := range []struct{ name, value string }{
		{name: "error", value: err.Error()},
		{name: "retry logs", value: output.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotContains(t, tc.value, "MOCK_TOKEN")
		})
	}
}

func TestDoHServfailFallsBack(t *testing.T) {
	query := new(dns.Msg).SetQuestion("host.example.", dns.TypeA)
	failed := new(dns.Msg).SetRcode(query, dns.RcodeServerFailure)
	raw, err := failed.Pack()
	require.NoError(t, err)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", dnsContentType)
		_, _ = w.Write(raw)
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	portNumber, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	cfg := newUpstreamConfig(config.Upstream{Net: config.NetProtocolHttps, Host: host, Port: uint16(portNumber)}, config.Upstreams{Timeout: config.Duration(time.Second)})
	primary := newUpstreamResolverUnchecked(cfg, &Bootstrap{})
	defer primary.upstreamClient.Close()
	primary.upstreamClient.(*httpUpstreamClient).client.Transport = srv.Client().Transport
	healthy := NewMockChainedResolver(t)
	healthy.EXPECT().String().Return("healthy").Maybe()
	healthy.EXPECT().Resolve(mock.Anything, mock.Anything).Return(&Response{Res: new(dns.Msg).SetReply(query), Reason: "healthy"}, nil).Once()
	group := newStrictResolver(config.UpstreamGroup{}, []Resolver{primary, healthy})
	response, err := group.Resolve(t.Context(), &Request{Req: query})
	require.NoError(t, err)
	require.Equal(t, "healthy", response.Reason)
}

func TestDoHRejectsPlaintextRedirect(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			var received atomic.Int32
			plaintext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if body, err := io.ReadAll(r.Body); err == nil && len(body) > 0 {
					received.Add(1)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer plaintext.Close()
			secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, plaintext.URL, code)
			}))
			defer secure.Close()
			client := createUpstreamClient(upstreamConfig{Net: config.NetProtocolHttps}).(*httpUpstreamClient)
			defer client.Close()
			client.client.Transport = secure.Client().Transport
			_, _, err := client.callExternal(t.Context(), new(dns.Msg).SetQuestion("host.example.", dns.TypeA), secure.URL)
			require.ErrorContains(t, err, "redirects must use HTTPS")
			require.Zero(t, received.Load())
		})
	}
}

// replyWithRR builds a reply to req whose answer section holds the single given record.
func replyWithRR(req *dns.Msg, rr string) *dns.Msg {
	resp := new(dns.Msg)
	resp.SetReply(req)

	parsed, err := dns.NewRR(rr)
	Expect(err).Should(Succeed())
	resp.Answer = []dns.RR{parsed}

	return resp
}

// newTestDOHUpstreamReplying creates a test DoH upstream that sends reply's message as it is,
// so a test can return a failure reply without SetReply replacing its response code.
func newTestDOHUpstreamReplying(reply func(request *dns.Msg) *dns.Msg) config.Upstream {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		panicOnError("can't read request: ", err)

		msg := new(dns.Msg)
		panicOnError("can't deserialize message: ", msg.Unpack(body))

		packed, err := reply(msg).Pack()
		panicOnError("can't serialize message: ", err)

		w.Header().Set("Content-Type", "application/dns-message")
		_, err = w.Write(packed)
		panicOnError("can't write response: ", err)
	}))
	DeferCleanup(server.Close)

	upstream, err := config.ParseUpstream(server.URL)
	panicOnError("can't resolve address: ", err)

	return upstream
}

var _ = Describe("UpstreamResolver", Label("upstreamResolver"), func() {
	var (
		sut       *UpstreamResolver
		sutConfig upstreamConfig

		ctx      context.Context
		cancelFn context.CancelFunc
	)

	BeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)

		sutConfig = newUpstreamConfig(config.Upstream{Host: "localhost"}, defaultUpstreamsConfig)
	})

	JustBeforeEach(func() {
		sut = newUpstreamResolverUnchecked(sutConfig, systemResolverBootstrap)
	})

	Describe("Type", func() {
		It("follows conventions", func() {
			expectValidResolverType(sut)
		})
	})

	Describe("IsEnabled", func() {
		It("is true", func() {
			Expect(sut.IsEnabled()).Should(BeTrue())
		})
	})

	Describe("LogConfig", func() {
		It("should log something", func() {
			logger, hook := log.NewMockLogger()

			sut.LogConfig(logger)

			Expect(hook.Records()).ShouldNot(BeEmpty())
		})

		When("certificate pinning is configured", func() {
			It("logs the number of pinned hashes", func() {
				logger, hook := log.NewMockLogger()

				cfg := newUpstreamConfig(config.Upstream{
					Net: config.NetProtocolTcpTls, Host: "localhost",
					CertificateFingerprints: []config.CertificateFingerprint{make([]byte, sha256.Size)},
				}, defaultUpstreamsConfig)

				cfg.LogConfig(logger)

				Expect(hook.Records()).ShouldNot(BeEmpty())
			})
		})
	})

	Describe("Using DNS upstream", func() {
		When("Configured DNS resolver can resolve query", func() {
			It("should return answer from DNS upstream", func() {
				mockUpstream := NewMockUDPUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("example.com.", A, "123.124.122.122"),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveTTL(BeNumerically("==", 123)),
							HaveReason(fmt.Sprintf("RESOLVED (%s)", sutConfig.Upstream)),
						),
					)
			})
		})
		When("Configured DNS resolver can't resolve query", func() {
			It("should return response code from DNS upstream", func() {
				mockUpstream := NewMockUDPUpstreamServer().WithAnswerError(dns.RcodeNameError)

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeNameError),
							HaveReason(fmt.Sprintf("RESOLVED (%s)", sutConfig.Upstream)),
						),
					)
			})
		})
		When("Configured DNS resolver fails", func() {
			It("should return error", func() {
				mockUpstream := NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
					return nil
				})

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
			})
		})
		When("Configured DNS resolver returns ServFail", func() {
			It("should return the failure response", func() {
				mockUpstream := NewMockUDPUpstreamServer().WithAnswerError(dns.RcodeServerFailure)

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				response, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(Succeed())
				Expect(response.Res.Rcode).Should(Equal(dns.RcodeServerFailure))
			})
		})
		When("Timeout occurs", func() {
			var counter atomic.Int32
			var attemptsWithTimeout atomic.Int32
			BeforeEach(func() {
				resolveFn := func(request *dns.Msg) *dns.Msg {
					// timeout on first x attempts
					if counter.Add(1) <= attemptsWithTimeout.Load() {
						time.Sleep(2 * timeout)
					}

					response, err := util.NewMsgWithAnswer("example.com", 123, A, "123.124.122.122")
					Expect(err).Should(Succeed())

					return response
				}

				mockUpstream := NewMockUDPUpstreamServer().WithAnswerFn(resolveFn)

				sutConfig.Upstream = mockUpstream.Start()
			})

			It("should perform a retry with 3 attempts", func() {
				By("2 attempts with timeout -> should resolve with third attempt", func() {
					counter.Store(0)
					attemptsWithTimeout.Store(2)

					Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
						Should(
							SatisfyAll(
								BeDNSRecord("example.com.", A, "123.124.122.122"),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
								HaveTTL(BeNumerically("==", 123)),
							),
						)
				})

				By("3 attempts with timeout -> should return error", func() {
					counter.Store(0)
					attemptsWithTimeout.Store(3)
					_, err := sut.Resolve(ctx, newRequest("example.com.", A))
					Expect(err).Should(HaveOccurred())
					Expect(err.Error()).Should(ContainSubstring("i/o timeout"))
				})
			})
		})

		When("user request is TCP", func() {
			When("TCP upstream connection fails", func() {
				BeforeEach(func() {
					mockUpstream := NewMockUDPUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")

					sutConfig.Upstream = mockUpstream.Start()
				})

				It("should also try with UDP", func() {
					req := newRequest("example.com.", A)
					req.Protocol = RequestProtocolTCP

					Expect(sut.Resolve(ctx, req)).
						Should(
							SatisfyAll(
								BeDNSRecord("example.com.", A, "123.124.122.122"),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
								HaveTTL(BeNumerically("==", 123)),
							),
						)
				})
			})
		})
	})

	Describe("Plain DNS UDP-first with TCP fallback", func() {
		// The suite-wide upstream timeout is tiny (50ms). These specs add small handler delays to
		// make the UDP-vs-TCP ordering deterministic, so raise the timeout comfortably above them.
		const handlerDelay = 30 * time.Millisecond

		BeforeEach(func() {
			sutConfig.Timeout = config.Duration(time.Second)
		})

		When("the UDP answer is clean (not truncated, question matches)", func() {
			It("returns the UDP answer and never dials TCP", func() {
				mockUpstream := newMockTCPUDPUpstreamServer(
					func(req *dns.Msg) *dns.Msg {
						// Delay UDP so a speculative TCP race (the old behavior) would win if started.
						time.Sleep(handlerDelay)

						return replyWithRR(req, "example.com. 123 IN A 1.2.3.4")
					},
					func(req *dns.Msg) *dns.Msg {
						return replyWithRR(req, "example.com. 123 IN A 5.6.7.8")
					},
				)

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(BeDNSRecord("example.com.", A, "1.2.3.4"))

				Expect(mockUpstream.UDPCallCount()).Should(Equal(1))
				Expect(mockUpstream.TCPCallCount()).Should(Equal(0))
			})
		})

		When("the UDP answer is truncated", func() {
			It("falls back to TCP and returns the TCP answer", func() {
				mockUpstream := newMockTCPUDPUpstreamServer(
					func(req *dns.Msg) *dns.Msg {
						resp := new(dns.Msg)
						resp.SetReply(req)
						resp.Truncated = true

						return resp
					},
					func(req *dns.Msg) *dns.Msg {
						return replyWithRR(req, "example.com. 123 IN A 5.6.7.8")
					},
				)

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(BeDNSRecord("example.com.", A, "5.6.7.8"))

				Expect(mockUpstream.UDPCallCount()).Should(Equal(1))
				Expect(mockUpstream.TCPCallCount()).Should(Equal(1))
			})
		})

		When("the UDP handler simulates a broken upstream (returns nil)", func() {
			It("falls back to TCP and returns the TCP answer", func() {
				mockUpstream := newMockTCPUDPUpstreamServer(
					func(req *dns.Msg) *dns.Msg {
						return nil // the mock answers with garbage the client can't parse
					},
					func(req *dns.Msg) *dns.Msg {
						return replyWithRR(req, "example.com. 123 IN A 5.6.7.8")
					},
				)

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(BeDNSRecord("example.com.", A, "5.6.7.8"))

				Expect(mockUpstream.UDPCallCount()).Should(Equal(1))
				Expect(mockUpstream.TCPCallCount()).Should(Equal(1))
			})
		})

		When("UDP is unreachable but TCP works", func() {
			It("falls back to TCP and returns the TCP answer", func() {
				mockUpstream := newMockTCPUDPUpstreamServer(
					nil, // UDP queries are refused, the handler is never reached
					func(req *dns.Msg) *dns.Msg {
						return replyWithRR(req, "example.com. 123 IN A 5.6.7.8")
					},
				)

				sutConfig.Upstream = mockUpstream.StartTCPOnly()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(BeDNSRecord("example.com.", A, "5.6.7.8"))

				Expect(mockUpstream.TCPCallCount()).Should(Equal(1))
			})
		})

		When("the UDP answer's question section doesn't match the request", func() {
			It("treats it as unusable and falls back to TCP", func() {
				mockUpstream := newMockTCPUDPUpstreamServer(
					func(req *dns.Msg) *dns.Msg {
						resp := new(dns.Msg)
						resp.SetReply(req)
						// A mismatched question section — some buggy/limited upstreams do this over UDP.
						resp.Question = []dns.Question{{
							Name: "wrong.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET,
						}}

						parsed, err := dns.NewRR("wrong.example. 123 IN A 1.2.3.4")
						Expect(err).Should(Succeed())
						resp.Answer = []dns.RR{parsed}

						return resp
					},
					func(req *dns.Msg) *dns.Msg {
						// Delay TCP so the (old) racing UDP answer would win and be returned if it could.
						time.Sleep(handlerDelay)

						return replyWithRR(req, "example.com. 123 IN A 5.6.7.8")
					},
				)

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(BeDNSRecord("example.com.", A, "5.6.7.8"))

				Expect(mockUpstream.TCPCallCount()).Should(Equal(1))
			})
		})

		When("the UDP answer's question section doesn't match and TCP is unreachable", func() {
			It("returns an error instead of the mismatched answer", func() {
				mockUpstream := newMockTCPUDPUpstreamServer(
					func(req *dns.Msg) *dns.Msg {
						resp := new(dns.Msg)
						resp.SetReply(req)
						resp.Question = []dns.Question{{
							Name: "wrong.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET,
						}}

						parsed, err := dns.NewRR("wrong.example. 123 IN A 1.2.3.4")
						Expect(err).Should(Succeed())
						resp.Answer = []dns.RR{parsed}

						return resp
					},
					nil, // TCP connections are refused, the handler is never reached
				)

				sutConfig.Upstream = mockUpstream.StartUDPOnly()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
			})
		})
	})

	Describe("EDNS0 UDP buffer floor for upstream queries", func() {
		When("the client did not request EDNS0", func() {
			It("advertises the buffer floor upstream but returns no OPT to the client", func() {
				var advertised atomic.Int32

				mockUpstream := newMockTCPUDPUpstreamServer(
					func(req *dns.Msg) *dns.Msg {
						if opt := req.IsEdns0(); opt != nil {
							advertised.Store(int32(opt.UDPSize()))
						}

						resp := replyWithRR(req, "example.com. 123 IN A 1.2.3.4")
						resp.SetEdns0(upstreamUDPBufferFloor, false) // a real upstream echoes EDNS0

						return resp
					},
					func(req *dns.Msg) *dns.Msg {
						return replyWithRR(req, "example.com. 123 IN A 5.6.7.8")
					},
				)

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				req := newRequest("example.com.", A)
				Expect(req.Req.IsEdns0()).Should(BeNil())

				resp, err := sut.Resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp).Should(BeDNSRecord("example.com.", A, "1.2.3.4"))

				Expect(advertised.Load()).Should(BeNumerically(">=", int32(upstreamUDPBufferFloor)))
				Expect(resp.Res.IsEdns0()).Should(BeNil())
			})
		})

		When("the client requests a larger EDNS0 buffer than the floor", func() {
			It("does not lower it to the floor", func() {
				const clientBuffer = 4096

				var advertised atomic.Int32

				mockUpstream := newMockTCPUDPUpstreamServer(
					func(req *dns.Msg) *dns.Msg {
						if opt := req.IsEdns0(); opt != nil {
							advertised.Store(int32(opt.UDPSize()))
						}

						return replyWithRR(req, "example.com. 123 IN A 1.2.3.4")
					},
					func(req *dns.Msg) *dns.Msg {
						return replyWithRR(req, "example.com. 123 IN A 5.6.7.8")
					},
				)

				sutConfig.Upstream = mockUpstream.Start()
				sut := newUpstreamResolverUnchecked(sutConfig, nil)

				req := newRequest("example.com.", A)
				req.Req.SetEdns0(clientBuffer, false)

				Expect(sut.Resolve(ctx, req)).Should(BeDNSRecord("example.com.", A, "1.2.3.4"))
				Expect(advertised.Load()).Should(Equal(int32(clientBuffer)))
			})
		})
	})

	// RFC 7871 §7.1.3: "If the Forwarding Resolver receives a REFUSED response when it sends a
	// query that includes a non-zero ADDRESS, it MUST retry with no ADDRESS."
	Describe("an upstream that refuses a query", func() {
		var (
			got  []string
			lock sync.Mutex
		)

		record := func(entry string) {
			lock.Lock()
			defer lock.Unlock()
			got = append(got, entry)
		}
		seen := func() []string {
			lock.Lock()
			defer lock.Unlock()

			return append([]string(nil), got...)
		}

		// ask sends a query with the option sent to an upstream that refuses the queries for
		// which refuses says so, and notes the ECS option of each query that the upstream got.
		ask := func(sent *dns.EDNS0_SUBNET, refuses func(*dns.EDNS0_SUBNET) bool) (*Response, error) {
			lock.Lock()
			got = nil
			lock.Unlock()

			sutConfig.Upstream = newTestDOHUpstreamReplying(func(request *dns.Msg) *dns.Msg {
				option := util.GetEdns0Option[*dns.EDNS0_SUBNET](request)
				if option == nil {
					record("none")
				} else {
					record(fmt.Sprintf("%s/%d", option.Address, option.SourceNetmask))
				}

				if refuses(option) {
					// with the option of the query, as 8.8.8.8 refuses
					refusal := new(dns.Msg).SetRcode(request, dns.RcodeRefused)
					if option != nil {
						util.SetEdns0Option(refusal, option)
					}

					return refusal
				}

				return replyWithRR(request, "example.com. 123 IN A 1.2.3.4")
			})
			resolver := newUpstreamResolverUnchecked(sutConfig, nil)
			resolver.upstreamClient.(*httpUpstreamClient).client.Transport.(*http.Transport).
				TLSClientConfig.InsecureSkipVerify = true
			defer func() { _ = resolver.Close() }()

			request := newRequest("example.com.", A)
			if sent != nil {
				request.Req.SetEdns0(1232, false)
				util.SetEdns0Option(request.Req, sent)
			}

			return resolver.Resolve(ctx, request)
		}

		withAddress := func(option *dns.EDNS0_SUBNET) bool { return option != nil && option.SourceNetmask > 0 }
		always := func(*dns.EDNS0_SUBNET) bool { return true }

		// RFC 7871 §7.1.2: with a prefix of 0 "FAMILY SHOULD be set to the transport over which the
		// query is sent", and the upstream "MUST NOT add the client's address information to its
		// queries". The upstream here is reached over IPv4.
		DescribeTable("for its client subnet is asked again with no address, and answers for that subnet alone",
			func(family uint16, address string, prefix, scope uint8) {
				sent := &dns.EDNS0_SUBNET{
					Code: dns.EDNS0SUBNET, Family: family, SourceNetmask: prefix, Address: net.ParseIP(address),
				}

				response, err := ask(sent, withAddress)
				Expect(err).Should(Succeed())
				Expect(response).Should(BeDNSRecord("example.com.", A, "1.2.3.4"))
				Expect(seen()).Should(Equal([]string{fmt.Sprintf("%s/%d", address, prefix), "0.0.0.0/0"}))

				// RFC 7871 §7.3.1: with a scope longer than the prefix, "valid only to answer client
				// queries that specify exactly the same SOURCE PREFIX-LENGTH"
				Expect(util.GetEdns0Option[*dns.EDNS0_SUBNET](response.Res)).Should(HaveValue(SatisfyAll(
					HaveField("Family", family),
					HaveField("Address", net.ParseIP(address)),
					HaveField("SourceNetmask", prefix),
					HaveField("SourceScope", scope),
				)))
			},
			Entry("the address of one client", uint16(1), "192.0.2.1", uint8(32), uint8(32)),
			Entry("a shorter prefix", uint16(1), "192.0.2.0", uint8(24), uint8(25)),
			Entry("an IPv6 address", uint16(2), "2001:db8::1", uint8(128), uint8(128)),
			Entry("an IPv6 prefix", uint16(2), "2001:db8::", uint8(56), uint8(57)),
		)

		It("gives its failure, for the client's query, when it refuses the query with no address too", func() {
			sent := &dns.EDNS0_SUBNET{
				Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24, Address: net.ParseIP("192.0.2.0"),
			}

			response, err := ask(sent, always)
			Expect(err).Should(Succeed())
			Expect(response).Should(HaveReturnCode(dns.RcodeRefused))
			Expect(response.Res).ShouldNot(HaveEdnsOption(dns.EDNS0SUBNET))
			Expect(seen()).Should(Equal([]string{"192.0.2.0/24", "0.0.0.0/0"}))
		})

		DescribeTable("is not asked again for a query that names no address",
			func(sent *dns.EDNS0_SUBNET, asked string) {
				Expect(ask(sent, always)).Should(HaveReturnCode(dns.RcodeRefused))
				Expect(seen()).Should(Equal([]string{asked}))
			},
			Entry("without the option", nil, "none"),
			Entry("with a prefix of no bits", &dns.EDNS0_SUBNET{
				Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 0, Address: net.ParseIP("0.0.0.0"),
			}, "0.0.0.0/0"),
			Entry("with an IPv6-family prefix of no bits sent over IPv4", &dns.EDNS0_SUBNET{
				Code: dns.EDNS0SUBNET, Family: 2, SourceNetmask: 0, Address: net.ParseIP("2001:db8::"),
			}, "0.0.0.0/0"),
			Entry("with an unknown-family prefix of no bits sent over IPv4", &dns.EDNS0_SUBNET{
				Code: dns.EDNS0SUBNET, Family: 0, SourceNetmask: 0, Address: net.ParseIP("192.0.2.0"),
			}, "0.0.0.0/0"),
		)
	})

	Describe("Using DNS over HTTPS (DoH) upstream", func() {
		var (
			respFn           func(request *dns.Msg) (response *dns.Msg)
			modifyHTTPRespFn func(w http.ResponseWriter)
		)

		BeforeEach(func() {
			respFn = func(_ *dns.Msg) *dns.Msg {
				response, err := util.NewMsgWithAnswer("example.com", 123, A, "123.124.122.122")

				Expect(err).Should(Succeed())

				return response
			}
		})

		transport := func() *http.Transport {
			upstreamClient := sut.upstreamClient.(*httpUpstreamClient)

			return upstreamClient.client.Transport.(*http.Transport)
		}

		JustBeforeEach(func() {
			sutConfig.Upstream = newTestDOHUpstream(respFn, modifyHTTPRespFn)
			sut = newUpstreamResolverUnchecked(sutConfig, nil)

			// use insecure certificates for test DoH upstream
			transport().TLSClientConfig.InsecureSkipVerify = true
		})

		When("a proxy is configured", func() {
			It("should use it", func() {
				proxy := TestHTTPProxy()

				transport().Proxy = proxy.ReqURL

				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())

				upstreamHostPort := net.JoinHostPort(sutConfig.Host, strconv.FormatUint(uint64(sutConfig.Port), 10))
				Expect(proxy.RequestTarget()).Should(Equal(upstreamHostPort))
			})
		})
		When("Configured DoH resolver can resolve query", func() {
			It("should return answer from DNS upstream", func() {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("example.com.", A, "123.124.122.122"),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveTTL(BeNumerically("==", 123)),
							HaveReason(fmt.Sprintf("RESOLVED (%s)", sutConfig.Upstream)),
						),
					)
			})
		})
		When("Configured DoH resolver returns wrong http status code", func() {
			BeforeEach(func() {
				modifyHTTPRespFn = func(w http.ResponseWriter) {
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			It("should return error", func() {
				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("http return code should be 200, but received 500"))
			})
		})
		When("Configured DoH resolver returns wrong content type", func() {
			BeforeEach(func() {
				// A cold TLS handshake under -race can exceed the suite's 50 ms timeout.
				sutConfig.Timeout = config.Duration(time.Second)
				modifyHTTPRespFn = func(w http.ResponseWriter) {
					w.Header().Set("Content-Type", "text")
				}
			})
			It("should return error", func() {
				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(
					ContainSubstring("http return content type should be 'application/dns-message', but was 'text'"),
				)
			})
		})
		When("Configured DoH resolver returns a body larger than a DNS message", func() {
			BeforeEach(func() {
				// A cold TLS handshake and oversized body under -race can exceed the suite's 50 ms timeout.
				sutConfig.Timeout = config.Duration(time.Second)
				modifyHTTPRespFn = func(w http.ResponseWriter) {
					_, err := w.Write(make([]byte, dns.MaxMsgSize+1))
					Expect(err).Should(Succeed())
				}
			})
			It("should return error", func() {
				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring(
					fmt.Sprintf("response body is larger than %d bytes", dns.MaxMsgSize),
				))
			})
		})
		When("Configured DoH resolver closes the connection mid-body", func() {
			BeforeEach(func() {
				modifyHTTPRespFn = func(w http.ResponseWriter) {
					// declare more body bytes than the handler writes, so reading the body fails
					w.Header().Set("Content-Length", "4096")
				}
			})
			It("should return error", func() {
				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("can't read response body"))
			})
		})
		When("Configured DoH resolver returns wrong content", func() {
			BeforeEach(func() {
				modifyHTTPRespFn = func(w http.ResponseWriter) {
					_, _ = w.Write([]byte("wrongcontent"))
				}
			})
			It("should return error", func() {
				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("can't unpack message"))
			})
		})
		When("Configured DoH resolver does not respond", func() {
			JustBeforeEach(func() {
				sutConfig.Upstream = config.Upstream{
					Net:  config.NetProtocolHttps,
					Host: "wronghost.example.com",
				}

				sut = newUpstreamResolverUnchecked(sutConfig, systemResolverBootstrap)
			})
			It("should return error", func() {
				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(Or(
					ContainSubstring("no such host"),
					ContainSubstring("i/o timeout"),
					ContainSubstring("Temporary failure in name resolution"),
				))
			})
		})
	})

	Describe("Using DNS over QUIC (DoQ) upstream", func() {
		BeforeEach(func() {
			// A cold QUIC/TLS handshake under -race can exceed the suite's 50 ms timeout.
			sutConfig.Timeout = config.Duration(time.Second)
		})

		When("Configured DoQ resolver can resolve query", func() {
			It("should return answer from DoQ upstream", func() {
				mockUpstream := NewMockDoQUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
				upstream := mockUpstream.Start()

				sutConfig.Upstream = upstream
				sut = newUpstreamResolverUnchecked(sutConfig, nil)

				// Override TLS config to skip certificate verification for test server
				quicClient := sut.upstreamClient.(*quicUpstreamClient)
				quicClient.tlsConfig.InsecureSkipVerify = true

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("example.com.", A, "123.124.122.122"),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveTTL(BeNumerically("==", 123)),
						),
					)
			})
		})

		When("DoQ upstream returns error code", func() {
			It("should return error response", func() {
				mockUpstream := NewMockDoQUpstreamServer().WithAnswerError(dns.RcodeServerFailure)
				upstream := mockUpstream.Start()

				sutConfig.Upstream = upstream
				sut = newUpstreamResolverUnchecked(sutConfig, nil)

				quicClient := sut.upstreamClient.(*quicUpstreamClient)
				quicClient.tlsConfig.InsecureSkipVerify = true

				failure, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(Succeed())
				Expect(failure.Res.Rcode).Should(Equal(dns.RcodeServerFailure))
				healthy := NewMockChainedResolver(GinkgoT())
				healthy.EXPECT().String().Return("healthy").Maybe()
				healthy.EXPECT().Resolve(mock.Anything, mock.Anything).
					Return(&Response{Res: new(dns.Msg).SetReply(newRequest("example.com.", A).Req), Reason: "healthy"}, nil).Once()
				group := newStrictResolver(config.UpstreamGroup{}, []Resolver{sut, healthy})
				response, err := group.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(Succeed())
				Expect(response.Reason).Should(Equal("healthy"))
			})
		})

		When("DoQ upstream is not reachable", func() {
			It("should return error", func() {
				sutConfig.Timeout = defaultUpstreamsConfig.Timeout
				sutConfig.Upstream = config.Upstream{
					Net:  config.NetProtocolQuic,
					Host: "127.0.0.1",
					Port: 1, // nothing listening here
				}
				sut = newUpstreamResolverUnchecked(sutConfig, systemResolverBootstrap)

				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(HaveOccurred())
			})
		})

		When("Multiple queries are sent", func() {
			It("should reuse the QUIC connection", func() {
				mockUpstream := NewMockDoQUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
				upstream := mockUpstream.Start()

				sutConfig.Upstream = upstream
				sut = newUpstreamResolverUnchecked(sutConfig, nil)

				quicClient := sut.upstreamClient.(*quicUpstreamClient)
				quicClient.tlsConfig.InsecureSkipVerify = true

				for range 3 {
					Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
						Should(
							SatisfyAll(
								BeDNSRecord("example.com.", A, "123.124.122.122"),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				}

				Expect(mockUpstream.GetCallCount()).Should(Equal(3))
				// Verify only a single QUIC connection was established (not one per query)
				Expect(mockUpstream.GetConnCount()).Should(Equal(1))
			})
		})
	})

	Describe("Certificate Pinning", Label("certificatePinning"), func() {
		var (
			testCert        *x509.Certificate
			testCertHash    [32]byte
			testCertHashB64 config.CertificateFingerprint
			wrongHash       [32]byte
			wrongHashB64    config.CertificateFingerprint
		)

		BeforeEach(func() {
			// Create a test certificate with TBSCertificate data
			// DNS stamps hash the RawTBSCertificate (To-Be-Signed Certificate), not the full certificate
			tbsData := []byte("test certificate data for pinning validation")
			testCert = &x509.Certificate{
				RawTBSCertificate: tbsData,
			}
			testCertHash = sha256.Sum256(testCert.RawTBSCertificate)
			testCertHashB64 = config.CertificateFingerprint(testCertHash[:])

			wrongHash = sha256.Sum256([]byte("wrong certificate data"))
			wrongHashB64 = config.CertificateFingerprint(wrongHash[:])
		})

		When("Certificate matches pinned hash", func() {
			It("should accept the certificate", func() {
				verifier := createCertificatePinningVerifier([]config.CertificateFingerprint{testCertHashB64})
				chains := [][]*x509.Certificate{{testCert}}

				err := verifier(nil, chains)
				Expect(err).ShouldNot(HaveOccurred())
			})
		})

		When("Certificate does not match pinned hash", func() {
			It("should reject the certificate", func() {
				verifier := createCertificatePinningVerifier([]config.CertificateFingerprint{wrongHashB64})
				chains := [][]*x509.Certificate{{testCert}}

				err := verifier(nil, chains)
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("certificate pinning failed"))
			})
		})

		When("Certificate chain contains pinned intermediate", func() {
			It("should accept the chain", func() {
				// DNS stamps hash RawTBSCertificate, not the full certificate
				leafCert := &x509.Certificate{RawTBSCertificate: []byte("leaf certificate")}
				intermediateCert := &x509.Certificate{RawTBSCertificate: []byte("intermediate certificate")}
				rootCert := &x509.Certificate{RawTBSCertificate: []byte("root certificate")}

				intermediateHash := sha256.Sum256(intermediateCert.RawTBSCertificate)
				intermediateHashB64 := config.CertificateFingerprint(intermediateHash[:])

				verifier := createCertificatePinningVerifier([]config.CertificateFingerprint{intermediateHashB64})
				chains := [][]*x509.Certificate{{leafCert, intermediateCert, rootCert}}

				err := verifier(nil, chains)
				Expect(err).ShouldNot(HaveOccurred())
			})
		})

		When("No verified chains are provided", func() {
			It("should reject", func() {
				verifier := createCertificatePinningVerifier([]config.CertificateFingerprint{testCertHashB64})
				chains := [][]*x509.Certificate{}

				err := verifier(nil, chains)
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("no verified certificate chains"))
			})
		})

		When("Pinned hashes contain invalid lengths", func() {
			It("should pre-filter and only use valid hashes", func() {
				invalidHash := config.CertificateFingerprint([]byte("invalid short hash"))
				verifier := createCertificatePinningVerifier([]config.CertificateFingerprint{
					invalidHash,     // Invalid (too short)
					testCertHashB64, // Valid (32 bytes)
				})
				chains := [][]*x509.Certificate{{testCert}}

				// Should succeed because the valid hash matches
				err := verifier(nil, chains)
				Expect(err).ShouldNot(HaveOccurred())
			})
		})

		When("Multiple valid hashes are pinned", func() {
			It("should accept if any hash matches", func() {
				// DNS stamps hash RawTBSCertificate
				cert1 := &x509.Certificate{RawTBSCertificate: []byte("certificate 1")}
				cert2 := &x509.Certificate{RawTBSCertificate: []byte("certificate 2")}

				hash1 := sha256.Sum256(cert1.RawTBSCertificate)
				hash2 := sha256.Sum256(cert2.RawTBSCertificate)

				verifier := createCertificatePinningVerifier([]config.CertificateFingerprint{
					config.CertificateFingerprint(hash1[:]),
					config.CertificateFingerprint(hash2[:]),
				})

				// Should accept cert1
				chains1 := [][]*x509.Certificate{{cert1}}
				err := verifier(nil, chains1)
				Expect(err).ShouldNot(HaveOccurred())

				// Should also accept cert2
				chains2 := [][]*x509.Certificate{{cert2}}
				err = verifier(nil, chains2)
				Expect(err).ShouldNot(HaveOccurred())
			})
		})

		When("Multiple chains are provided", func() {
			It("should accept if any chain contains a pinned certificate", func() {
				// DNS stamps hash RawTBSCertificate
				cert1 := &x509.Certificate{RawTBSCertificate: []byte("certificate 1")}
				cert2 := &x509.Certificate{RawTBSCertificate: []byte("certificate 2")}

				hash2 := sha256.Sum256(cert2.RawTBSCertificate)
				hash2B64 := config.CertificateFingerprint(hash2[:])

				verifier := createCertificatePinningVerifier([]config.CertificateFingerprint{hash2B64})

				// First chain has cert1 (no match), second chain has cert2 (match)
				chains := [][]*x509.Certificate{
					{cert1},
					{cert2},
				}

				err := verifier(nil, chains)
				Expect(err).ShouldNot(HaveOccurred())
			})
		})

		When("Enhanced error messages for pinning failures", func() {
			It("should provide detailed information when pinning fails", func() {
				// Create multiple certificates in a chain
				cert1 := &x509.Certificate{Raw: []byte("certificate 1")}
				cert2 := &x509.Certificate{Raw: []byte("certificate 2")}
				cert3 := &x509.Certificate{Raw: []byte("certificate 3")}

				// Wrong hash that won't match any certificate
				wrongHash := sha256.Sum256([]byte("wrong certificate"))
				wrongHashB64 := config.CertificateFingerprint(wrongHash[:])

				verifier := createCertificatePinningVerifier([]config.CertificateFingerprint{wrongHashB64})

				// Multiple chains with multiple certs
				chains := [][]*x509.Certificate{
					{cert1, cert2},
					{cert1, cert3},
				}

				err := verifier(nil, chains)

				// Should fail with detailed error message
				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("certificate pinning failed"))
				// Should mention certificate count
				Expect(err.Error()).Should(ContainSubstring("checked 4 certificates"))
				// Should mention chain count
				Expect(err.Error()).Should(ContainSubstring("across 2 chains"))
				// Should mention pinned hash count
				Expect(err.Error()).Should(ContainSubstring("1 pinned hash"))
				// Should suggest updating DNS stamp
				Expect(err.Error()).Should(ContainSubstring("try updating DNS stamp"))
			})
		})
	})
})

var _ = Describe("UpstreamResolver connection pooling", Label("upstreamResolver", "connPool"), func() {
	var (
		ctx      context.Context
		cancelFn context.CancelFunc
	)

	BeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)
	})

	Describe("TLS session cache", func() {
		It("is enabled for DoT upstreams", func() {
			cfg := newUpstreamConfig(
				config.Upstream{Net: config.NetProtocolTcpTls, Host: "localhost", Port: 853},
				defaultUpstreamsConfig,
			)

			client, ok := createUpstreamClient(cfg).(*dnsUpstreamClient)
			Expect(ok).Should(BeTrue())
			Expect(client.tcpClient.TLSConfig.ClientSessionCache).ShouldNot(BeNil())
		})

		It("is enabled for DoH upstreams", func() {
			cfg := newUpstreamConfig(
				config.Upstream{Net: config.NetProtocolHttps, Host: "localhost", Port: 443, Path: "/dns-query"},
				defaultUpstreamsConfig,
			)

			client, ok := createUpstreamClient(cfg).(*httpUpstreamClient)
			Expect(ok).Should(BeTrue())

			transport, ok := client.client.Transport.(*http.Transport)
			Expect(ok).Should(BeTrue())
			Expect(transport.TLSClientConfig.ClientSessionCache).ShouldNot(BeNil())
		})

		It("is enabled for DoQ upstreams", func() {
			cfg := newUpstreamConfig(
				config.Upstream{Net: config.NetProtocolQuic, Host: "localhost", Port: 853},
				defaultUpstreamsConfig,
			)

			client, ok := createUpstreamClient(cfg).(*quicUpstreamClient)
			Expect(ok).Should(BeTrue())
			Expect(client.tlsConfig.ClientSessionCache).ShouldNot(BeNil())
		})
	})

	Describe("TLS session resumption with certificate pinning", func() {
		// Go does not invoke VerifyPeerCertificate (our pinning check) on resumed
		// TLS sessions, so resumption must be disabled when a cert is pinned —
		// otherwise pooled re-dials would silently skip the pin.
		pinnedFingerprint := []config.CertificateFingerprint{make([]byte, sha256.Size)}

		It("is disabled for cert-pinned DoT upstreams", func() {
			cfg := newUpstreamConfig(
				config.Upstream{
					Net: config.NetProtocolTcpTls, Host: "localhost", Port: 853,
					CertificateFingerprints: pinnedFingerprint,
				},
				defaultUpstreamsConfig,
			)

			client, ok := createUpstreamClient(cfg).(*dnsUpstreamClient)
			Expect(ok).Should(BeTrue())
			Expect(client.tcpClient.TLSConfig.ClientSessionCache).Should(BeNil())
		})

		It("is disabled for cert-pinned DoH upstreams", func() {
			cfg := newUpstreamConfig(
				config.Upstream{
					Net: config.NetProtocolHttps, Host: "localhost", Port: 443, Path: "/dns-query",
					CertificateFingerprints: pinnedFingerprint,
				},
				defaultUpstreamsConfig,
			)

			client, ok := createUpstreamClient(cfg).(*httpUpstreamClient)
			Expect(ok).Should(BeTrue())

			transport, ok := client.client.Transport.(*http.Transport)
			Expect(ok).Should(BeTrue())
			Expect(transport.TLSClientConfig.ClientSessionCache).Should(BeNil())
		})

		It("is disabled for cert-pinned DoQ upstreams", func() {
			cfg := newUpstreamConfig(
				config.Upstream{
					Net: config.NetProtocolQuic, Host: "localhost", Port: 853,
					CertificateFingerprints: pinnedFingerprint,
				},
				defaultUpstreamsConfig,
			)

			client, ok := createUpstreamClient(cfg).(*quicUpstreamClient)
			Expect(ok).Should(BeTrue())
			Expect(client.tlsConfig.ClientSessionCache).Should(BeNil())
		})
	})

	Describe("MockDoTUpstreamServer misuse", func() {
		It("panics with a clear message when started without an answer", func() {
			Expect(func() { NewMockDoTUpstreamServer().Start() }).
				Should(PanicWith(ContainSubstring("answer")))
		})
	})

	Describe("callExternal without a pool", func() {
		It("falls back to the tcp client instead of nil-dereferencing the pool", func() {
			// A connection-oriented client with neither a udp client nor a pool
			// (e.g. a future tcp-only client) must surface an error, not panic.
			client := &dnsUpstreamClient{tcpClient: &dns.Client{Net: transportTCP}}

			_, _, err := client.callExternal(ctx, newRequest("example.com.", A).Req, "127.0.0.1:0")
			Expect(err).Should(HaveOccurred())
		})
	})

	Describe("DoH client request building", func() {
		When("the request message can't be packed", func() {
			It("returns a pack error without sending anything", func() {
				client := &httpUpstreamClient{client: http.DefaultClient, host: "example.com"}

				msg := new(dns.Msg)
				msg.Question = []dns.Question{{
					Name: "not-fully-qualified", Qtype: dns.TypeA, Qclass: dns.ClassINET,
				}}

				_, _, err := client.callExternal(ctx, msg, "https://127.0.0.1:1/dns-query")
				Expect(err).Should(MatchError(ContainSubstring("can't pack message")))
			})
		})

		When("the upstream URL is invalid", func() {
			It("returns a request creation error", func() {
				client := &httpUpstreamClient{client: http.DefaultClient, host: "example.com"}

				_, _, err := client.callExternal(ctx, newRequest("example.com.", A).Req, "ht tp://invalid")
				Expect(err).Should(MatchError(ContainSubstring("can't create the new request")))
			})
		})
	})

	Describe("createUpstreamClient", func() {
		When("a CommonName from a DNS stamp is set", func() {
			It("uses it as the TLS server name instead of the host", func() {
				cfg := newUpstreamConfig(config.Upstream{
					Net: config.NetProtocolTcpTls, Host: "1.2.3.4", Port: 853, CommonName: "dot.example.com",
				}, defaultUpstreamsConfig)

				client, ok := createUpstreamClient(cfg).(*dnsUpstreamClient)
				Expect(ok).Should(BeTrue())
				Expect(client.tcpClient.TLSConfig.ServerName).Should(Equal("dot.example.com"))
			})
		})
	})

	Describe("udpRequestWithBufferFloor", func() {
		When("the request advertises an EDNS0 buffer below the floor", func() {
			It("raises it on a copy, keeping the DO bit and leaving the original untouched", func() {
				msg := util.NewMsgWithQuestion("example.com.", A)
				msg.SetEdns0(512, true)

				raised := udpRequestWithBufferFloor(msg)

				Expect(raised).ShouldNot(BeIdenticalTo(msg))
				Expect(raised.IsEdns0().UDPSize()).Should(Equal(uint16(upstreamUDPBufferFloor)))
				Expect(raised.IsEdns0().Do()).Should(BeTrue())
				Expect(msg.IsEdns0().UDPSize()).Should(Equal(uint16(512)))
			})
		})
	})

	Describe("responseMatchesRequest", func() {
		When("the response has a different number of questions than the request", func() {
			It("doesn't match", func() {
				req := util.NewMsgWithQuestion("example.com.", A)
				resp := util.NewMsgWithQuestion("example.com.", A)
				resp.Question = append(resp.Question, resp.Question[0])

				Expect(responseMatchesRequest(req, resp)).Should(BeFalse())
			})
		})
	})

	Describe("TCP-only upstream client (DoT path)", func() {
		When("the upstream responds with SERVFAIL", func() {
			It("returns the failure response like the UDP/TCP path", func() {
				mockUpstream := newMockTCPUDPUpstreamServer(
					nil, // a TCP-only client never dials UDP
					func(req *dns.Msg) *dns.Msg {
						resp := new(dns.Msg)
						resp.SetReply(req)
						resp.Rcode = dns.RcodeServerFailure

						return resp
					},
				)
				upstream := mockUpstream.StartTCPOnly()

				client := &dnsUpstreamClient{tcpClient: &dns.Client{Net: transportTCP}}
				url := client.fmtURL(net.ParseIP(upstream.Host), upstream.Port, "")

				response, _, err := client.callExternal(ctx, newRequest("example.com.", A).Req, url)
				Expect(err).Should(Succeed())
				Expect(response.Rcode).Should(Equal(dns.RcodeServerFailure))
			})
		})
	})

	Describe("upstreamClient.Close", func() {
		DescribeTable("closes cleanly for every protocol",
			func(upstream config.Upstream) {
				client := createUpstreamClient(newUpstreamConfig(upstream, defaultUpstreamsConfig))
				Expect(client.Close()).Should(Succeed())
			},
			Entry("tcp+udp", config.Upstream{Net: config.NetProtocolTcpUdp, Host: "localhost", Port: 53}),
			Entry("DoT", config.Upstream{Net: config.NetProtocolTcpTls, Host: "localhost", Port: 853}),
			Entry("DoH", config.Upstream{Net: config.NetProtocolHttps, Host: "localhost", Port: 443, Path: "/dns-query"}),
			Entry("DoQ", config.Upstream{Net: config.NetProtocolQuic, Host: "localhost", Port: 853}),
		)
	})

	Describe("DoT connection reuse", func() {
		// newDoTResolver builds a resolver pointing at the mock server and trusts
		// its self-signed certificate. The pool shares the tcpClient's TLS config,
		// so InsecureSkipVerify applies to pooled dials too.
		newDoTResolverWith := func(upstream config.Upstream, upstreams config.Upstreams) *UpstreamResolver {
			cfg := newUpstreamConfig(upstream, upstreams)
			r := newUpstreamResolverUnchecked(cfg, systemResolverBootstrap)
			client := r.upstreamClient.(*dnsUpstreamClient)
			client.tcpClient.TLSConfig.InsecureSkipVerify = true

			// Close the pool after the spec so idle client connections don't linger.
			DeferCleanup(client.Close)

			return r
		}

		newDoTResolver := func(upstream config.Upstream) *UpstreamResolver {
			// A cold TLS handshake under -race can exceed the suite's 50 ms timeout.
			upstreams := defaultUpstreamsConfig
			upstreams.Timeout = config.Duration(2 * time.Second)

			return newDoTResolverWith(upstream, upstreams)
		}

		It("reuses a single connection across multiple queries", func() {
			mock := NewMockDoTUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
			sut := newDoTResolver(mock.Start())

			for range 3 {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(SatisfyAll(
						BeDNSRecord("example.com.", A, "123.124.122.122"),
						HaveResponseType(ResponseTypeRESOLVED),
						HaveReturnCode(dns.RcodeSuccess),
					))
			}

			Expect(mock.GetCallCount()).Should(Equal(3))
			// A single connection serves all three queries.
			Expect(mock.GetConnCount()).Should(Equal(1))

			stats := sut.upstreamClient.(*dnsUpstreamClient).pool.stats()
			Expect(stats.dialed).Should(Equal(int64(1)))
		})

		It("pipelines concurrent queries over one connection", func() {
			// Replies come back after varying delays, so out of order.
			var n atomic.Int32

			mock := NewMockDoTUpstreamServer().
				WithAnswerRR("example.com 123 IN A 123.124.122.122").
				WithReplyDelay(func(*dns.Msg) time.Duration {
					return time.Duration(n.Add(1)%7) * 5 * time.Millisecond
				})

			// The suite's 50 ms attempt timeout is too short for a burst sharing one
			// TLS dial under -race: a timed-out query is re-sent and skews the count.
			upstreams := defaultUpstreamsConfig
			upstreams.Timeout = config.Duration(2 * time.Second)
			sut := newDoTResolverWith(mock.Start(), upstreams)

			const queries = 50

			errs := make(chan error, queries)

			for range queries {
				go func() {
					defer GinkgoRecover()

					resp, err := sut.Resolve(ctx, newRequest("example.com.", A))
					if err == nil && resp.Res.Rcode != dns.RcodeSuccess {
						err = errors.New(dns.RcodeToString[resp.Res.Rcode])
					}

					errs <- err
				}()
			}

			for range queries {
				Expect(<-errs).Should(Succeed())
			}

			Expect(mock.GetCallCount()).Should(Equal(queries))
			// One dial served the whole burst.
			Expect(mock.GetConnCount()).Should(Equal(1))
			Expect(sut.upstreamClient.(*dnsUpstreamClient).pool.stats().dialed).Should(Equal(int64(1)))
		})

		It("opens another connection only when every connection to the address is full", func() {
			mock := NewMockDoTUpstreamServer().
				WithAnswerRR("example.com 123 IN A 123.124.122.122").
				WithReplyDelay(func(*dns.Msg) time.Duration { return time.Second })

			upstreams := defaultUpstreamsConfig
			upstreams.Timeout = config.Duration(3 * time.Second)
			sut := newDoTResolverWith(mock.Start(), upstreams)
			pool := sut.upstreamClient.(*dnsUpstreamClient).pool
			pool.maxInFlight = 2

			const queries = 5

			errs := make(chan error, queries)

			for range queries {
				go func() {
					defer GinkgoRecover()

					_, err := sut.Resolve(ctx, newRequest("example.com.", A))
					errs <- err
				}()
			}

			for range queries {
				Expect(<-errs).Should(Succeed())
			}

			// Replies take a second, so all five are in flight at once: two per connection.
			Expect(mock.GetConnCount()).Should(Equal(3))
			Expect(pool.stats().dialed).Should(Equal(int64(3)))
		})

		It("transparently recovers when the upstream closed a pooled connection", func() {
			// The server drops the connection after each query, so every query
			// after the first finds the previous connection closed.
			mock := NewMockDoTUpstreamServer().
				WithAnswerRR("example.com 123 IN A 123.124.122.122").
				WithCloseAfter(1)
			sut := newDoTResolver(mock.Start())

			for range 2 {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(SatisfyAll(
						BeDNSRecord("example.com.", A, "123.124.122.122"),
						HaveResponseType(ResponseTypeRESOLVED),
						HaveReturnCode(dns.RcodeSuccess),
					))
			}

			Expect(mock.GetCallCount()).Should(Equal(2))
			// A fresh connection per query because each was closed server-side.
			Expect(mock.GetConnCount()).Should(Equal(2))
			Expect(sut.upstreamClient.(*dnsUpstreamClient).pool.stats().dialed).Should(Equal(int64(2)))
		})

		It("dials a new connection once the old one sat idle past the TTL", func() {
			mock := NewMockDoTUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
			sut := newDoTResolver(mock.Start())
			pool := sut.upstreamClient.(*dnsUpstreamClient).pool

			Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
				Should(HaveReturnCode(dns.RcodeSuccess))

			later := time.Now().Add(connPoolIdleTimeout + time.Second)
			pool.now = func() time.Time { return later }

			Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
				Should(HaveReturnCode(dns.RcodeSuccess))

			Expect(mock.GetConnCount()).Should(Equal(2))
			Expect(pool.stats().dialed).Should(Equal(int64(2)))
			// The idle connection was closed, not just replaced.
			Eventually(mock.openConnCount).Should(Equal(1))
		})

		It("fails every query waiting on a dial that fails, and keeps no connection", func() {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).Should(Succeed())

			port, err := config.ConvertPort(strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
			Expect(err).Should(Succeed())
			Expect(listener.Close()).Should(Succeed())

			sut := newDoTResolver(config.Upstream{Net: config.NetProtocolTcpTls, Host: "127.0.0.1", Port: port})

			const queries = 10

			errs := make(chan error, queries)

			for range queries {
				go func() {
					defer GinkgoRecover()

					_, err := sut.Resolve(ctx, newRequest("example.com.", A))
					errs <- err
				}()
			}

			for range queries {
				Expect(<-errs).Should(HaveOccurred())
			}

			pool := sut.upstreamClient.(*dnsUpstreamClient).pool
			Expect(pool.openCount()).Should(BeZero())
			Expect(pool.stats().dialed).Should(BeZero())
		})

		When("the server closes the connection a query was sent on", func() {
			// Several TLS dials must fit in one attempt, too tight for the suite's 50 ms under -race.
			newResolver := func(mock *MockDoTUpstreamServer) *UpstreamResolver {
				upstreams := defaultUpstreamsConfig
				upstreams.Timeout = config.Duration(2 * time.Second)

				return newDoTResolverWith(mock.Start(), upstreams)
			}

			It("sends the query again on a new connection", func() {
				mock := NewMockDoTUpstreamServer().
					WithAnswerRR("example.com 123 IN A 123.124.122.122").
					WithHangUps(connPoolMaxAttempts - 1)
				sut := newResolver(mock)

				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(SatisfyAll(
						BeDNSRecord("example.com.", A, "123.124.122.122"),
						HaveReturnCode(dns.RcodeSuccess),
					))

				Expect(mock.GetCallCount()).Should(Equal(connPoolMaxAttempts))
				stats := sut.upstreamClient.(*dnsUpstreamClient).pool.stats()
				Expect(stats.dialed).Should(Equal(int64(connPoolMaxAttempts)))
				Expect(stats.retried).Should(Equal(int64(connPoolMaxAttempts - 1)))
			})

			It("gives up after connPoolMaxAttempts attempts", func() {
				mock := NewMockDoTUpstreamServer().
					WithAnswerRR("example.com 123 IN A 123.124.122.122").
					WithHangUps(connPoolMaxAttempts)
				sut := newResolver(mock)

				_, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(MatchError(errConnClosed))

				Expect(mock.GetCallCount()).Should(Equal(connPoolMaxAttempts))
				Expect(sut.upstreamClient.(*dnsUpstreamClient).pool.stats().retried).
					Should(Equal(int64(connPoolMaxAttempts - 1)))
			})
		})

		It("closes pooled connections when the client is closed", func() {
			mock := NewMockDoTUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
			sut := newDoTResolver(mock.Start())

			Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
				Should(HaveReturnCode(dns.RcodeSuccess))

			client := sut.upstreamClient.(*dnsUpstreamClient)
			Expect(client.pool.openCount()).Should(Equal(1))

			Expect(client.Close()).Should(Succeed())
			Expect(client.pool.openCount()).Should(Equal(0))
		})

		It("does not leak server goroutines when the mock is closed", func() {
			mock := NewMockDoTUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
			sut := newDoTResolver(mock.Start())

			Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
				Should(HaveReturnCode(dns.RcodeSuccess))

			// The query left a handleConn goroutine serving the accepted connection.
			Eventually(mock.openConnCount).Should(Equal(1))

			mock.Close()

			// Closing the server must close accepted connections too, so handleConn
			// unblocks from ReadMsg and exits instead of leaking.
			Eventually(mock.openConnCount).Should(Equal(0))
		})
	})

	Describe("DoH connection reuse", func() {
		// newDoHResolver builds a resolver pointing at the mock server and trusts
		// its self-signed certificate.
		newDoHResolver := func(upstream config.Upstream) *UpstreamResolver {
			cfg := newUpstreamConfig(upstream, defaultUpstreamsConfig)
			// A cold TLS handshake under -race can exceed the suite's 50 ms timeout.
			cfg.Timeout = config.Duration(time.Second)

			r := newUpstreamResolverUnchecked(cfg, systemResolverBootstrap)
			client := r.upstreamClient.(*httpUpstreamClient)
			client.client.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true

			DeferCleanup(client.Close)

			return r
		}

		It("reuses a single connection across multiple queries", func() {
			mock := NewMockDoHUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
			sut := newDoHResolver(mock.Start())

			for range 3 {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(HaveReturnCode(dns.RcodeSuccess))
			}

			Expect(mock.GetCallCount()).Should(Equal(3))
			// A single keep-alive connection serves all three queries.
			Expect(mock.GetConnCount()).Should(Equal(1))
		})

		It("transparently recovers when the upstream closed a pooled connection", func() {
			mock := NewMockDoHUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
			sut := newDoHResolver(mock.Start())

			Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
				Should(HaveReturnCode(dns.RcodeSuccess))

			// The upstream drops the idle connection brolly still has pooled. The
			// next query goes out on it and fails without ever being served.
			mock.KillOpenConns()

			Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
				Should(SatisfyAll(
					BeDNSRecord("example.com.", A, "123.124.122.122"),
					HaveResponseType(ResponseTypeRESOLVED),
					HaveReturnCode(dns.RcodeSuccess),
				))

			// Two queries served, on a fresh connection for the second.
			Expect(mock.GetCallCount()).Should(Equal(2))
			Expect(mock.GetConnCount()).Should(Equal(2))
		})

		It("recovers when every pooled connection was closed", func() {
			// Fill the idle pool with more than one connection, so a single retry
			// could otherwise pick a second dead connection. The barrier keeps both
			// queries in flight at once, so they cannot share one connection.
			mock := NewMockDoHUpstreamServer().
				WithAnswerRR("example.com 123 IN A 123.124.122.122").
				WithConcurrentRequests(2)
			sut := newDoHResolver(mock.Start())

			var wg sync.WaitGroup
			for range 2 {
				wg.Add(1)

				go func() {
					defer GinkgoRecover()
					defer wg.Done()

					Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
						Should(HaveReturnCode(dns.RcodeSuccess))
				}()
			}

			wg.Wait()
			Expect(mock.GetConnCount()).Should(Equal(2))

			mock.KillOpenConns()

			Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
				Should(HaveReturnCode(dns.RcodeSuccess))
		})

		It("gives up instead of retrying forever when the upstream never answers", func() {
			mock := NewMockDoHUpstreamServer().WithAnswerRR("example.com 123 IN A 123.124.122.122")
			sut := newDoHResolver(mock.Start())

			mock.KillAll()

			_, err := sut.Resolve(ctx, newRequest("example.com.", A))
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("can't perform https request"))
		})

		// newStaleConnClient builds a DoH client whose first `stale` requests fail
		// the way a query sent over a connection the upstream closed while it sat
		// in the keep-alive pool does. See stalePooledConnTransport for why the
		// httptest-based mock cannot reach a retry that is itself stale.
		newStaleConnClient := func(stale int32) (*httpUpstreamClient, *stalePooledConnTransport) {
			transport := &stalePooledConnTransport{
				answerFn: rrAnswerFn("example.com 123 IN A 123.124.122.122"),
			}
			transport.staleAttempts.Store(stale)

			return &httpUpstreamClient{
				client:    &http.Client{Transport: transport},
				host:      "example.com",
				userAgent: "test",
			}, transport
		}

		It("retries again when the retry itself lands on a stale pooled connection", func() {
			client, transport := newStaleConnClient(2)

			resp, _, err := client.callExternal(ctx, newRequest("example.com.", A).Req, dohTestURL)
			Expect(err).Should(Succeed())
			Expect(resp.Answer).Should(HaveLen(1))
			Expect(resp.Answer[0].String()).Should(ContainSubstring("123.124.122.122"))

			// Two attempts on stale connections, then a fresh one that is served.
			Expect(transport.GetCallCount()).Should(Equal(3))
		})

		It("gives up once the attempt budget is spent, however many connections are stale", func() {
			client, transport := newStaleConnClient(100)

			_, _, err := client.callExternal(ctx, newRequest("example.com.", A).Req, dohTestURL)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("can't perform https request"))

			// Bounded: the client stops after its attempt budget rather than
			// working through the pool until something answers.
			Expect(transport.GetCallCount()).Should(Equal(3))
		})
	})

	Describe("DoH Host header", func() {
		DescribeTable("sends the upstream's host, with an IPv6 literal in brackets",
			func(upstream, wantHost string) {
				u, err := config.ParseUpstream(upstream)
				Expect(err).Should(Succeed())

				client := createUpstreamClient(newUpstreamConfig(u, defaultUpstreamsConfig)).(*httpUpstreamClient)
				answer := &stalePooledConnTransport{answerFn: rrAnswerFn("example.com 123 IN A 123.124.122.122")}

				var gotHost string

				client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					gotHost = req.Host

					return answer.RoundTrip(req)
				})

				_, _, err = client.callExternal(ctx, newRequest("example.com.", A).Req, dohTestURL)
				Expect(err).Should(Succeed())
				Expect(gotHost).Should(Equal(wantHost))
			},
			Entry("name", "https://dns.example.com/dns-query", "dns.example.com"),
			Entry("IPv4 address", "https://1.1.1.1/dns-query", "1.1.1.1"),
			Entry("IPv6 address", "https://[2606:4700:4700::1111]/dns-query", "[2606:4700:4700::1111]"),
			Entry("IPv6 address with a port", "https://[2606:4700:4700::1111]:8443/dns-query", "[2606:4700:4700::1111]"),
		)
	})

	Describe("TLS session resumption", func() {
		// The fix configures a ClientSessionCache. We assert the client-side
		// effect we control: a session ticket is cached and then offered on the
		// next dial. (Whether a given upstream completes resumption is up to the
		// server; real DoT resolvers do.)
		It("caches the TLS session and offers it on reconnect", func() {
			// The server drops each connection after 3 queries, so the 4th query
			// must reconnect — by which point the session ticket has been cached.
			mock := NewMockDoTUpstreamServer().
				WithAnswerRR("example.com 123 IN A 123.124.122.122").
				WithCloseAfter(3)
			cfg := newUpstreamConfig(mock.Start(), defaultUpstreamsConfig)
			// Session resumption tests reconnect correctness, not scheduler latency under race instrumentation.
			cfg.Timeout = config.Duration(time.Second)
			sut := newUpstreamResolverUnchecked(cfg, systemResolverBootstrap)

			cache := &observingSessionCache{inner: tls.NewLRUClientSessionCache(0)}
			client := sut.upstreamClient.(*dnsUpstreamClient)
			client.tcpClient.TLSConfig.InsecureSkipVerify = true
			client.tcpClient.TLSConfig.ClientSessionCache = cache
			DeferCleanup(client.Close)

			for range 4 {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(HaveReturnCode(dns.RcodeSuccess))
			}

			// A reconnect happened: 3 queries on the first connection, then a fresh one.
			Expect(mock.GetConnCount()).Should(BeNumerically(">=", 2))
			// The client cached a session ticket and offered it on the reconnect.
			Expect(cache.puts.Load()).Should(BeNumerically(">=", 1))
			Expect(cache.getHits.Load()).Should(BeNumerically(">=", 1))
		})
	})
})

// observingSessionCache wraps a tls.ClientSessionCache to count non-nil Puts
// (sessions cached) and Get hits (sessions offered on reconnect), so tests can
// assert that TLS session resumption is enabled and exercised.
type observingSessionCache struct {
	inner   tls.ClientSessionCache
	puts    atomic.Int32
	getHits atomic.Int32
}

func (o *observingSessionCache) Get(key string) (*tls.ClientSessionState, bool) {
	cs, ok := o.inner.Get(key)
	if ok {
		o.getHits.Add(1)
	}

	return cs, ok
}

func (o *observingSessionCache) Put(key string, cs *tls.ClientSessionState) {
	if cs != nil {
		o.puts.Add(1)
	}

	o.inner.Put(key, cs)
}
