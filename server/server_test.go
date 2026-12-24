package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creasty/defaults"
	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/helpertest/dnstest"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	httpBasePort  = 4000
	adminBasePort = 4500
	dnsBasePort   = 5000
	dnsBasePort2  = 55000
	httpsBasePort = 6000
	tlsBasePort   = 8000
)

func TestResolveValidatesEDNSVersion(t *testing.T) {
	t.Parallel()
	server := &Server{
		cfg: &config.Config{Upstreams: config.Upstreams{Timeout: config.Duration(time.Second)}},
		queryResolver: resolver.NewCustomDNSResolver(config.CustomDNS{Mapping: config.CustomDNSMapping{
			"edns.example": {&dns.A{A: net.IPv4(192, 0, 2, 1)}},
		}}),
	}
	for _, tc := range []struct {
		name         string
		version      uint8
		duplicateECS bool
		wantRcode    int
		wantAnswers  int
	}{
		{name: "EDNS0", version: 0, wantRcode: dns.RcodeSuccess, wantAnswers: 1},
		{name: "unsupported version", version: 1, wantRcode: dns.RcodeBadVers},
		{name: "duplicate ECS options", duplicateECS: true, wantRcode: dns.RcodeFormatError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := new(dns.Msg).SetQuestion("edns.example.", dns.TypeA)
			query.SetEdns0(1232, false)
			query.IsEdns0().SetVersion(tc.version)
			if tc.duplicateECS {
				query.IsEdns0().Option = []dns.EDNS0{
					&dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24, Address: net.IPv4(192, 0, 2, 0).To4()},
					&dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24, Address: net.IPv4(198, 51, 100, 0).To4()},
				}
			}
			response, err := server.resolve(t.Context(), &model.Request{Req: query})
			require.NoError(t, err)

			wire, err := response.Res.Pack()
			require.NoError(t, err)
			decoded := new(dns.Msg)
			require.NoError(t, decoded.Unpack(wire))
			require.Equal(t, tc.wantRcode, decoded.Rcode)
			require.Len(t, decoded.Answer, tc.wantAnswers)
			require.NotNil(t, decoded.IsEdns0())
			require.Zero(t, decoded.IsEdns0().Version())
			if tc.duplicateECS || tc.version != 0 {
				require.Nil(t, util.GetEdns0Option[*dns.EDNS0_SUBNET](decoded))
			}
		})
	}
}

type closingResolver struct {
	MockChainedResolver

	closeFn func() error
}

func (r *closingResolver) Close() error { return r.closeFn() }

type contextClosingResolver struct {
	MockChainedResolver

	closeFn        func() error
	closeContextFn func(context.Context) error
}

func (r *contextClosingResolver) Close() error { return r.closeFn() }

func (r *contextClosingResolver) CloseContext(ctx context.Context) error {
	return r.closeContextFn(ctx)
}

var (
	mockClientName                                               atomic.Value
	sut                                                          *Server
	err                                                          error
	baseURL                                                      string
	queryURL                                                     string
	adminClient                                                  *http.Client
	googleMockUpstream, fritzboxMockUpstream, clientMockUpstream *dnstest.MockUDPUpstreamServer
)

var _ = BeforeSuite(func() {
	mockClientName.Store("")
	baseURL = fmt.Sprintf("https://%s/", GetHostPort("127.0.0.1", adminBasePort))
	adminTransport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} // test fixture certificate
	DeferCleanup(adminTransport.CloseIdleConnections)
	adminClient = &http.Client{Transport: adminTransport, Timeout: 5 * time.Second}
	queryURL = fmt.Sprintf("http://%s/dns-query", GetHostPort("localhost", httpBasePort))
	var upstreamGoogle, upstreamFritzbox, upstreamClient config.Upstream
	ctx, cancelFn := context.WithCancel(context.Background())
	DeferCleanup(cancelFn)
	googleMockUpstream = dnstest.NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
		if request.Question[0].Name == "error." {
			return nil
		}
		response, err := util.NewMsgWithAnswer(
			util.ExtractDomain(request.Question[0]), 123, A, "123.124.122.122",
		)

		Expect(err).Should(Succeed())

		return response
	})

	fritzboxMockUpstream = dnstest.NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
		response, err := util.NewMsgWithAnswer(
			util.ExtractDomain(request.Question[0]), 3600, A, "192.168.178.2",
		)

		Expect(err).Should(Succeed())

		return response
	})

	clientMockUpstream = dnstest.NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
		var clientName string

		if name, ok := mockClientName.Load().(string); ok && name != "" {
			clientName = name
		} else {
			clientName = "localhost"
		}

		response, err := util.NewMsgWithAnswer(
			util.ExtractDomain(request.Question[0]), 3600, dns.Type(dns.TypePTR), clientName,
		)

		Expect(err).Should(Succeed())

		return response
	})

	upstreamClient = clientMockUpstream.Start()
	upstreamFritzbox = fritzboxMockUpstream.Start()
	upstreamGoogle = googleMockUpstream.Start()

	tmpDir := NewTmpFolder("server")
	certPem := writeCertPem(tmpDir)
	keyPem := writeKeyPem(tmpDir)
	doubleclickFile := tmpDir.CreateStringFile("doubleclick.net.txt", "doubleclick.net", "doubleclick.net.cn")
	bildFile := tmpDir.CreateStringFile("www.bild.de.txt", "www.bild.de")
	heiseFile := tmpDir.CreateStringFile("heise.de.txt", "heise.de")
	youtubeFile := tmpDir.CreateStringFile("youtube.com.txt", "youtube.com")

	cfg := &config.Config{
		CustomDNS: config.CustomDNS{
			CustomTTL: config.Duration(3600 * time.Second),
			Mapping: config.CustomDNSMapping{
				"custom.lan": {&dns.A{A: net.ParseIP("192.168.178.55")}},
				"lan.home":   {&dns.A{A: net.ParseIP("192.168.178.56")}},
			},
		},
		Conditional: config.ConditionalUpstream{
			Mapping: config.ConditionalUpstreamMapping{
				Upstreams: map[string][]config.Upstream{
					"net.cn":    {upstreamClient},
					"fritz.box": {upstreamFritzbox},
				},
			},
		},
		Blocking: config.Blocking{
			Denylists: map[string][]config.BytesSource{
				"ads": config.NewBytesSources(
					doubleclickFile.Path,
					bildFile.Path,
					heiseFile.Path,
				),
				"youtube": config.NewBytesSources(youtubeFile.Path),
			},
			Allowlists: map[string][]config.BytesSource{
				"ads":       config.NewBytesSources(heiseFile.Path),
				"allowlist": config.NewBytesSources(heiseFile.Path),
			},
			ClientGroupsBlock: map[string][]string{
				"default":         {"ads"},
				"clAllowlistOnly": {"allowlist"},
				"clAdsAndYoutube": {"ads", "youtube"},
				"clYoutubeOnly":   {"youtube"},
			},
			BlockType: "zeroIp",
			BlockTTL:  config.Duration(6 * time.Hour),
		},
		Upstreams: config.Upstreams{
			Timeout: config.Duration(250 * time.Millisecond),
			Groups:  map[string][]config.Upstream{"default": {upstreamGoogle}},
		},
		ClientLookup: config.ClientLookup{
			Upstream: upstreamClient,
		},

		Ports: config.Ports{
			Admin:   config.ListenConfig{GetHostPort("127.0.0.1", adminBasePort)},
			DNS:     config.ListenConfig{GetHostPort("", dnsBasePort)},
			TLS:     config.ListenConfig{GetHostPort("", tlsBasePort)},
			HTTP:    config.ListenConfig{GetHostPort("", httpBasePort)},
			HTTPS:   config.ListenConfig{GetHostPort("", httpsBasePort)},
			DOHPath: "/dns-query",
		},
		CertFile: certPem.Path,
		KeyFile:  keyPem.Path,
	}

	// create server
	sut, err = NewServer(ctx, cfg)
	Expect(err).Should(Succeed())

	errChan := make(chan error, 10)

	// start server
	go sut.Start(ctx, errChan)
	DeferCleanup(func() { Expect(sut.Stop(ctx)).Should(Succeed()) })

	Consistently(errChan, "1s").ShouldNot(Receive())
})

var _ = Describe("Running DNS server", func() {
	var (
		ctx      context.Context
		cancelFn context.CancelFunc
	)
	BeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)
	})
	Describe("performing DNS request with running server", func() {
		BeforeEach(func() {
			mockClientName.Store("")
			// reset client cache
			clientNamesResolver, err := resolver.GetFromChainWithType[*resolver.ClientNamesResolver](sut.queryResolver)
			Expect(err).Should(Succeed())

			clientNamesResolver.FlushCache()
		})

		Context("DNS query is resolvable via external DNS", func() {
			It("should return valid answer", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("google.de.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("google.de.", A, "123.124.122.122"),
							HaveTTL(BeNumerically("==", 123)),
						),
					)
			})
		})
		Context("Custom DNS entry with exact match", func() {
			It("should return valid answer", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("custom.lan.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("custom.lan.", A, "192.168.178.55"),
							HaveTTL(BeNumerically("==", 3600)),
						),
					)
			})
		})
		Context("Custom DNS entry with sub domain", func() {
			It("should return valid answer", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("host.lan.home.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("host.lan.home.", A, "192.168.178.56"),
							HaveTTL(BeNumerically("==", 3600)),
						),
					)
			})
		})
		Context("Conditional upstream", func() {
			It("should resolve query via conditional upstream resolver", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("host.fritz.box.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("host.fritz.box.", A, "192.168.178.2"),
							HaveTTL(BeNumerically("==", 3600)),
						),
					)
			})
		})
		Context("Conditional upstream blocking", func() {
			It("Query should be blocked, domain is in default group", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("doubleclick.net.cn.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("doubleclick.net.cn.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
						),
					)
			})
		})
		Context("Blocking default group", func() {
			It("Query should be blocked, domain is in default group", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("doubleclick.net.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("doubleclick.net.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
						),
					)
			})
		})
		Context("Blocking default group with sub domain", func() {
			It("Query with subdomain should be blocked, domain is in default group", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("www.bild.de.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.bild.de.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
						),
					)
			})
		})
		Context("no blocking default group with sub domain", func() {
			It("Query with should not be blocked, sub domain is not in denylist", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("bild.de.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("bild.de.", A, "123.124.122.122"),
							HaveTTL(BeNumerically("<=", 123)),
						),
					)
			})
		})
		Context("domain is on allow/denylist default group", func() {
			It("Query with should not be blocked, domain is on allow/denylist", func() {
				Expect(requestServer(ctx, util.NewMsgWithQuestion("heise.de.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("heise.de.", A, "123.124.122.122"),
							HaveTTL(BeNumerically("<=", 123)),
						),
					)
			})
		})
		Context("domain is on client specific allowlist", func() {
			It("Query with should not be blocked, domain is on client's allowlist", func() {
				mockClientName.Store("clAllowlistOnly")
				Expect(requestServer(ctx, util.NewMsgWithQuestion("heise.de.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("heise.de.", A, "123.124.122.122"),
							HaveTTL(BeNumerically("<=", 123)),
						),
					)
			})
		})
		Context("block client allowlist only", func() {
			It("Query with should be blocked, client has only allowlist, domain is not on client's allowlist", func() {
				mockClientName.Store("clAllowlistOnly")
				Expect(requestServer(ctx, util.NewMsgWithQuestion("google.de.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("google.de.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
						),
					)
			})
		})
		Context("block client with 2 groups", func() {
			It("Query with should be blocked, domain is on black list", func() {
				mockClientName.Store("clAdsAndYoutube")

				Expect(requestServer(ctx, util.NewMsgWithQuestion("www.bild.de.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.bild.de.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
						),
					)

				Expect(requestServer(ctx, util.NewMsgWithQuestion("youtube.com.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("youtube.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
						),
					)
			})
		})
		Context("client with 1 group: no block if domain in other group", func() {
			It("Query with should not be blocked, domain is on black list in another group", func() {
				mockClientName.Store("clYoutubeOnly")

				Expect(requestServer(ctx, util.NewMsgWithQuestion("www.bild.de.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.bild.de.", A, "123.124.122.122"),
							HaveTTL(BeNumerically("<=", 123)),
						),
					)
			})
		})
		Context("block client with 1 group", func() {
			It("Query with should not  blocked, domain is on black list in client's group", func() {
				mockClientName.Store("clYoutubeOnly")

				Expect(requestServer(ctx, util.NewMsgWithQuestion("youtube.com.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("youtube.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
						),
					)
			})
		})
		Context("health check", func() {
			It("Should always return dummy response", func() {
				resp := requestServer(ctx, util.NewMsgWithQuestion("healthcheck.brolly.", A))

				Expect(resp.Answer).Should(BeEmpty())
			})
		})
	})

	Describe("Root endpoint", func() {
		When("Root URL is called", func() {
			It("should serve the dashboard without a path redirect", func() {
				client := &http.Client{
					Transport: adminClient.Transport,
					CheckRedirect: func(req *http.Request, via []*http.Request) error {
						return http.ErrUseLastResponse
					},
				}
				resp, err := client.Get(baseURL)
				Expect(err).Should(Succeed())
				DeferCleanup(resp.Body.Close)
				Expect(resp).Should(
					SatisfyAll(
						HaveHTTPStatus(http.StatusOK),
						HaveHTTPHeaderWithValue("Location", ""),
					),
				)
			})
		})
	})
	DescribeTable("does not host application documentation", func(path string) {
		resp, err := adminClient.Get(baseURL + path)
		Expect(err).Should(Succeed())
		DeferCleanup(resp.Body.Close)
		Expect(resp.StatusCode).Should(Equal(http.StatusNotFound), path)
	},
		Entry("OpenAPI", "docs/openapi.yaml"),
		Entry("configuration schema", "docs/config.schema.json"),
		Entry("interactive page", "static/rapidoc.html"),
		Entry("interactive script", "static/rapidoc-min.js"),
	)

	Describe("DOH endpoint", func() {
		DescribeTable("reports DoH rate limiting as HTTP 429",
			func(method string, realLimiter bool) {
				upstream := NewMockChainedResolver(GinkgoT())
				var chain resolver.ChainedResolver = upstream
				if realLimiter {
					limiter := resolver.NewRateLimitingResolver(ctx, config.RateLimit{
						Enable: true, Rate: 1, Burst: 1, IPv4Prefix: 32, IPv6Prefix: 64,
					})
					response, err := util.NewMsgWithAnswer("example.com.", 123, A, "192.0.2.1")
					Expect(err).Should(Succeed())
					upstream.EXPECT().Resolve(mock.Anything, mock.Anything).
						Return(&model.Response{Res: response}, nil).Once()
					chain = resolver.Chain(limiter, upstream)
				} else {
					upstream.EXPECT().Resolve(mock.Anything, mock.Anything).
						Return(nil, fmt.Errorf("wrapped limit: %w", model.ErrRateLimited)).Once()
				}
				server := &Server{queryResolver: chain, cfg: &config.Config{
					Upstreams: config.Upstreams{Timeout: config.Duration(time.Second)},
				}}
				raw, err := util.NewMsgWithQuestion("example.com.", A).Pack()
				Expect(err).Should(Succeed())
				target := "/dns-query"
				if method == http.MethodGet {
					target += "?dns=" + base64.RawURLEncoding.EncodeToString(raw)
				}
				request := httptest.NewRequestWithContext(ctx, method, target, bytes.NewReader(raw))
				request.Header.Set(contentTypeHeader, dnsContentType)
				response := httptest.NewRecorder()
				if realLimiter {
					first := httptest.NewRecorder()
					server.processDohMessage(raw, first, request)
					Expect(first.Code).Should(Equal(http.StatusOK))
				}
				if method == http.MethodGet {
					server.dohGetRequestHandler(response, request)
				} else {
					server.dohPostRequestHandler(response, request)
				}
				Expect(response.Code).Should(Equal(http.StatusTooManyRequests))
				Expect(response.Body.Len()).Should(BeNumerically(">", 0))
				Expect(response.Header().Get(contentTypeHeader)).ShouldNot(Equal(dnsContentType))
			},
			Entry("GET wrapped error", http.MethodGet, false),
			Entry("POST wrapped error", http.MethodPost, false),
			Entry("GET exhausted bucket", http.MethodGet, true),
			Entry("POST exhausted bucket", http.MethodPost, true),
		)

		DescribeTable("rejects invalid DoH bodies at the correct boundary",
			func(method string, size, status int) {
				raw := bytes.Repeat([]byte{'t'}, size)
				// Keep the header valid so malformed question data reaches body parsing.
				copy(raw, []byte{0, 1, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0})
				target := queryURL
				if method == http.MethodGet {
					target += "?dns=" + base64.RawURLEncoding.EncodeToString(raw)
				}
				request, err := http.NewRequestWithContext(ctx, method, target, nil)
				Expect(err).Should(Succeed())
				if method == http.MethodPost {
					request.Body = io.NopCloser(bytes.NewReader(raw))
					request.ContentLength = -1
					request.Header.Set(contentTypeHeader, dnsContentType)
				}
				response, err := http.DefaultClient.Do(request)
				Expect(err).Should(Succeed())
				DeferCleanup(response.Body.Close)
				Expect(response).Should(HaveHTTPStatus(status))
			},
			Entry("GET malformed 513 bytes", http.MethodGet, 513, http.StatusBadRequest),
			Entry("POST malformed 513 bytes", http.MethodPost, 513, http.StatusBadRequest),
			Entry("POST chunked oversized body", http.MethodPost, dns.MaxMsgSize+1, http.StatusRequestEntityTooLarge),
		)

		DescribeTable("accepts legal padded DoH queries",
			func(method string, size int) {
				name := fmt.Sprintf("padding-%s-%d.example.com.", strings.ToLower(method), size)
				msg := util.NewMsgWithQuestion(name, A)
				msg.SetEdns0(dns.MaxMsgSize, false)
				padding := &dns.EDNS0_PADDING{}
				msg.IsEdns0().Option = append(msg.IsEdns0().Option, padding)
				raw, err := msg.Pack()
				Expect(err).Should(Succeed())
				padding.Padding = make([]byte, size-len(raw))
				raw, err = msg.Pack()
				Expect(err).Should(Succeed())
				Expect(raw).Should(HaveLen(size))
				response, err := util.NewMsgWithAnswer(name, 123, A, "123.124.122.122")
				Expect(err).Should(Succeed())
				response.SetReply(msg)
				upstream := NewMockChainedResolver(GinkgoT())
				upstream.EXPECT().Resolve(mock.Anything, mock.MatchedBy(func(req *model.Request) bool {
					opt := req.Req.IsEdns0()

					return req.Req.Len() < size && req.Req.Question[0].Name == name &&
						opt != nil && len(opt.Option) == 0 && opt.UDPSize() == dns.MaxMsgSize
				})).Return(&model.Response{Res: response}, nil).Once()
				server := &Server{queryResolver: upstream, cfg: &config.Config{
					Upstreams: config.Upstreams{Timeout: config.Duration(time.Second)},
				}}
				// Isolate HTTP ingress from the UDP fixture's independent datagram size limit.
				httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						server.dohGetRequestHandler(w, r)
					} else {
						server.dohPostRequestHandler(w, r)
					}
				}))
				DeferCleanup(httpServer.Close)
				var resp *http.Response
				if method == http.MethodGet {
					resp, err = http.Get(httpServer.URL + "?dns=" + base64.RawURLEncoding.EncodeToString(raw))
				} else {
					resp, err = http.Post(httpServer.URL, dnsContentType, bytes.NewReader(raw))
				}
				Expect(err).Should(Succeed())
				DeferCleanup(resp.Body.Close)
				Expect(resp).Should(HaveHTTPStatus(http.StatusOK))
				body, err := io.ReadAll(resp.Body)
				Expect(err).Should(Succeed())
				answer := new(dns.Msg)
				Expect(answer.Unpack(body)).Should(Succeed())
				Expect(answer.Answer).Should(BeDNSRecord(name, A, "123.124.122.122"))
			},
			Entry("GET 600 bytes", http.MethodGet, 600),
			Entry("POST 600 bytes", http.MethodPost, 600),
			Entry("GET maximum DNS message", http.MethodGet, dns.MaxMsgSize),
			Entry("POST maximum DNS message", http.MethodPost, dns.MaxMsgSize),
		)

		Context("DOH over GET (RFC 8484)", func() {
			When("DOH get request with 'example.com' is performed", func() {
				It("should get a valid response", func() {
					resp, err := http.Get(queryURL + "?dns=AAABAAABAAAAAAAAA3d3dwdleGFtcGxlA2NvbQAAAQAB")
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusOK))
					Expect(resp).Should(HaveHTTPHeaderWithValue("Content-type", "application/dns-message"))
					Expect(resp).Should(HaveHTTPHeaderWithValue("cache-control", "private, max-age=123"))

					rawMsg, err := io.ReadAll(resp.Body)
					Expect(err).Should(Succeed())

					msg := new(dns.Msg)
					err = msg.Unpack(rawMsg)
					Expect(err).Should(Succeed())

					Expect(msg.Answer).Should(BeDNSRecord("www.example.com.", A, "123.124.122.122"))
				})
			})
			When("DOH get request with a non-UTF-8 client ID in the URL is performed", func() {
				It("should still get a valid response", func() {
					resp, err := http.Get(queryURL + "/a%FFb?dns=AAABAAABAAAAAAAAA3d3dwdleGFtcGxlA2NvbQAAAQAB")
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusOK))
					Expect(resp).Should(HaveHTTPHeaderWithValue("Content-type", "application/dns-message"))

					rawMsg, err := io.ReadAll(resp.Body)
					Expect(err).Should(Succeed())

					msg := new(dns.Msg)
					err = msg.Unpack(rawMsg)
					Expect(err).Should(Succeed())

					Expect(msg.Rcode).Should(Equal(dns.RcodeSuccess))
					Expect(msg.Answer).Should(BeDNSRecord("www.example.com.", A, "123.124.122.122"))
				})
			})
			When("Request does not contain a valid DNS message", func() {
				It("should return 'Bad Request'", func() {
					resp, err := http.Get(queryURL + "?dns=xxxx")
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusBadRequest))
				})
			})
			When("Request's parameter does not contain a valid base64'", func() {
				It("should return 'Bad Request'", func() {
					resp, err := http.Get(queryURL + "?dns=äöä")
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusBadRequest))
				})
			})
			When("Request does not contain a dns parameter", func() {
				It("should return 'Bad Request'", func() {
					resp, err := http.Get(queryURL + "?test")
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusBadRequest))
				})
			})
			When("Request's dns parameter is too long'", func() {
				It("should return 'URI Too Long'", func() {
					longBase64msg := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{'t'}, dns.MaxMsgSize+1))

					resp, err := http.Get(queryURL + "?dns=" + longBase64msg)
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusRequestURITooLong))
				})
			})
		})
		Context("DOH over POST (RFC 8484)", func() {
			var (
				resp *http.Response
				msg  *dns.Msg
			)
			When("DOH post request with 'example.com' is performed", func() {
				It("should get a valid response", func() {
					msg = util.NewMsgWithQuestion("www.example.com.", A)
					rawDNSMessage, err := msg.Pack()
					Expect(err).Should(Succeed())

					resp, err = http.Post(queryURL,
						"application/dns-message", bytes.NewReader(rawDNSMessage))
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(
						SatisfyAll(
							HaveHTTPStatus(http.StatusOK),
							HaveHTTPHeaderWithValue("Content-type", "application/dns-message"),
						),
					)

					rawMsg, err := io.ReadAll(resp.Body)
					Expect(err).Should(Succeed())

					msg = new(dns.Msg)
					err = msg.Unpack(rawMsg)
					Expect(err).Should(Succeed())

					Expect(msg.Answer).Should(BeDNSRecord("www.example.com.", A, "123.124.122.122"))
				})
				It("should get a valid response, clientId is passed", func() {
					msg = util.NewMsgWithQuestion("www.example.com.", A)
					rawDNSMessage, err := msg.Pack()
					Expect(err).Should(Succeed())

					resp, err = http.Post(queryURL+"/client123",
						"application/dns-message", bytes.NewReader(rawDNSMessage))
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(
						SatisfyAll(
							HaveHTTPStatus(http.StatusOK),
							HaveHTTPHeaderWithValue("Content-type", "application/dns-message"),
						),
					)
					rawMsg, err := io.ReadAll(resp.Body)
					Expect(err).Should(Succeed())

					msg = new(dns.Msg)
					err = msg.Unpack(rawMsg)
					Expect(err).Should(Succeed())

					Expect(msg.Answer).Should(BeDNSRecord("www.example.com.", A, "123.124.122.122"))
				})
			})
			When("POST payload exceeds the maximum DNS message size", func() {
				It("should return 'Payload Too Large'", func() {
					largeMessage := bytes.Repeat([]byte{'t'}, dns.MaxMsgSize+1)

					resp, err = http.Post(queryURL, "application/dns-message", bytes.NewReader(largeMessage))
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusRequestEntityTooLarge))
				})
			})
			When("Request has wrong type", func() {
				It("should return 'Unsupported Media Type'", func() {
					resp, err = http.Post(queryURL, "application/text", bytes.NewReader([]byte("a")))
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusUnsupportedMediaType))
				})
			})
			When("DNS error occurs", func() {
				It("should return 'ServFail'", func() {
					msg = util.NewMsgWithQuestion("error.", A)
					rawDNSMessage, err := msg.Pack()
					Expect(err).Should(Succeed())

					resp, err = http.Post(queryURL,
						"application/dns-message", bytes.NewReader(rawDNSMessage))
					Expect(err).Should(Succeed())
					DeferCleanup(resp.Body.Close)

					Expect(resp).Should(HaveHTTPStatus(http.StatusOK))

					body, err := io.ReadAll(resp.Body)
					Expect(err).Should(Succeed())

					msg := new(dns.Msg)
					Expect(msg.Unpack(body)).Should(Succeed())
					Expect(msg.Rcode).Should(Equal(dns.RcodeServerFailure))
				})
			})
			When("Internal error occurs", func() {
				It("should return 'ServFail'", func() {
					// Do not mutate a resolver chain while the running listeners read it.
					broken := &Server{cfg: sut.cfg}
					msg = util.NewMsgWithQuestion("error.", A)
					rawDNSMessage, err := msg.Pack()
					Expect(err).Should(Succeed())

					post := httptest.NewRequestWithContext(ctx, http.MethodPost, "/dns-query", bytes.NewReader(rawDNSMessage))
					post.Header.Set(contentTypeHeader, dnsContentType)
					answer := httptest.NewRecorder()
					broken.dohPostRequestHandler(answer, post)
					Expect(answer).Should(HaveHTTPStatus(http.StatusOK))

					msg := new(dns.Msg)
					Expect(msg.Unpack(answer.Body.Bytes())).Should(Succeed())
					Expect(msg.Rcode).Should(Equal(dns.RcodeServerFailure))
				})
			})
		})
	})

	Describe("PROXY protocol", func() {
		It("uses the PROXY source address for DoT requests", func() {
			srv := newProxyProtocolTestServer(ctx, func(ports *config.Ports) {
				ports.TLS = config.ListenConfig{"127.0.0.1:0"}
				ports.ProxyProtocol = config.ProxyProtocolListeners{config.ProxyProtocolTypeTls}
			})
			addr := srv.dnsServers[0].Listener.Addr().String()

			expectedIP := net.ParseIP("192.0.2.10")
			response := util.NewMsgWithQuestion("example.com.", A)
			response.SetReply(response)

			mockResolver := NewMockChainedResolver(GinkgoT())
			mockResolver.EXPECT().Resolve(mock.Anything, mock.MatchedBy(func(req *model.Request) bool {
				return expectedIP.Equal(req.ClientIP) && req.Protocol == model.RequestProtocolTCP
			})).Return(&model.Response{Res: response}, nil).Once()
			srv.queryResolver = mockResolver

			rawConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			Expect(err).Should(Succeed())
			DeferCleanup(rawConn.Close)

			_, err = rawConn.Write([]byte(proxyProtocolLine(expectedIP, net.ParseIP("127.0.0.1"))))
			Expect(err).Should(Succeed())

			tlsConn := tls.Client(rawConn, &tls.Config{InsecureSkipVerify: true})
			Expect(tlsConn.HandshakeContext(ctx)).Should(Succeed())

			dnsConn := &dns.Conn{Conn: tlsConn}
			query := util.NewMsgWithQuestion("example.com.", A)
			Expect(dnsConn.WriteMsg(query)).Should(Succeed())

			msg, err := dnsConn.ReadMsg()
			Expect(err).Should(Succeed())
			Expect(msg.Rcode).Should(Equal(dns.RcodeSuccess))
		})

		It("uses the PROXY source address for HTTPS DoH requests", func() {
			srv := newProxyProtocolTestServer(ctx, func(ports *config.Ports) {
				ports.HTTPS = config.ListenConfig{"127.0.0.1:0"}
				ports.ProxyProtocol = config.ProxyProtocolListeners{config.ProxyProtocolTypeHttps}
			})
			addr := firstHTTPListenerAddr(srv)

			expectedIP := net.ParseIP("192.0.2.11")
			response := util.NewMsgWithQuestion("example.com.", A)
			response.SetReply(response)

			mockResolver := NewMockChainedResolver(GinkgoT())
			mockResolver.EXPECT().Resolve(mock.Anything, mock.MatchedBy(func(req *model.Request) bool {
				return expectedIP.Equal(req.ClientIP) && req.Protocol == model.RequestProtocolTCP
			})).Return(&model.Response{Res: response}, nil).Once()
			srv.queryResolver = mockResolver

			rawConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			Expect(err).Should(Succeed())
			DeferCleanup(rawConn.Close)

			_, err = rawConn.Write([]byte(proxyProtocolLine(expectedIP, net.ParseIP("127.0.0.1"))))
			Expect(err).Should(Succeed())

			tlsConn := tls.Client(rawConn, &tls.Config{InsecureSkipVerify: true})
			Expect(tlsConn.HandshakeContext(ctx)).Should(Succeed())

			query := util.NewMsgWithQuestion("example.com.", A)
			rawQuery, err := query.Pack()
			Expect(err).Should(Succeed())

			req, err := http.NewRequest(http.MethodPost, "https://"+addr+"/dns-query", bytes.NewReader(rawQuery))
			Expect(err).Should(Succeed())
			req.Header.Set(contentTypeHeader, dnsContentType)

			Expect(req.Write(tlsConn)).Should(Succeed())
			resp, err := http.ReadResponse(bufio.NewReader(tlsConn), req)
			Expect(err).Should(Succeed())
			DeferCleanup(resp.Body.Close)
			Expect(resp).Should(HaveHTTPStatus(http.StatusOK))
		})

		It("uses the PROXY source address for DNS-over-TCP requests", func() {
			srv := newProxyProtocolTestServer(ctx, func(ports *config.Ports) {
				ports.DNS = config.ListenConfig{"127.0.0.1:0"}
				ports.ProxyProtocol = config.ProxyProtocolListeners{config.ProxyProtocolTypeDns}
			})

			var addr string
			for _, dnsSrv := range srv.dnsServers {
				if dnsSrv.Net == "tcp" {
					addr = dnsSrv.Listener.Addr().String()
				}
			}
			Expect(addr).ShouldNot(BeEmpty())

			expectedIP := net.ParseIP("192.0.2.12")
			response := util.NewMsgWithQuestion("example.com.", A)
			response.SetReply(response)

			mockResolver := NewMockChainedResolver(GinkgoT())
			mockResolver.EXPECT().Resolve(mock.Anything, mock.MatchedBy(func(req *model.Request) bool {
				return expectedIP.Equal(req.ClientIP) && req.Protocol == model.RequestProtocolTCP
			})).Return(&model.Response{Res: response}, nil).Once()
			srv.queryResolver = mockResolver

			rawConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			Expect(err).Should(Succeed())
			DeferCleanup(rawConn.Close)

			_, err = rawConn.Write([]byte(proxyProtocolLine(expectedIP, net.ParseIP("127.0.0.1"))))
			Expect(err).Should(Succeed())

			dnsConn := &dns.Conn{Conn: rawConn}
			query := util.NewMsgWithQuestion("example.com.", A)
			Expect(dnsConn.WriteMsg(query)).Should(Succeed())

			msg, err := dnsConn.ReadMsg()
			Expect(err).Should(Succeed())
			Expect(msg.Rcode).Should(Equal(dns.RcodeSuccess))
		})

		It("uses the PROXY source address for HTTP DoH requests", func() {
			srv := newProxyProtocolTestServer(ctx, func(ports *config.Ports) {
				ports.HTTP = config.ListenConfig{"127.0.0.1:0"}
				ports.ProxyProtocol = config.ProxyProtocolListeners{config.ProxyProtocolTypeHttp}
			})
			addr := firstHTTPListenerAddr(srv)

			expectedIP := net.ParseIP("192.0.2.13")
			response := util.NewMsgWithQuestion("example.com.", A)
			response.SetReply(response)

			mockResolver := NewMockChainedResolver(GinkgoT())
			mockResolver.EXPECT().Resolve(mock.Anything, mock.MatchedBy(func(req *model.Request) bool {
				return expectedIP.Equal(req.ClientIP) && req.Protocol == model.RequestProtocolTCP
			})).Return(&model.Response{Res: response}, nil).Once()
			srv.queryResolver = mockResolver

			rawConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			Expect(err).Should(Succeed())
			DeferCleanup(rawConn.Close)

			_, err = rawConn.Write([]byte(proxyProtocolLine(expectedIP, net.ParseIP("127.0.0.1"))))
			Expect(err).Should(Succeed())

			query := util.NewMsgWithQuestion("example.com.", A)
			rawQuery, err := query.Pack()
			Expect(err).Should(Succeed())

			req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/dns-query", bytes.NewReader(rawQuery))
			Expect(err).Should(Succeed())
			req.Header.Set(contentTypeHeader, dnsContentType)

			Expect(req.Write(rawConn)).Should(Succeed())
			resp, err := http.ReadResponse(bufio.NewReader(rawConn), req)
			Expect(err).Should(Succeed())
			DeferCleanup(resp.Body.Close)
			Expect(resp).Should(HaveHTTPStatus(http.StatusOK))
		})

		It("keeps HTTPS working without PROXY protocol enabled", func() {
			client := &http.Client{Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			}}

			resp, err := client.Get(fmt.Sprintf("https://%s/dns-query?dns=AAABAAABAAAAAAAAA3d3dwdleGFtcGxlA2NvbQAAAQAB", GetHostPort("localhost", httpsBasePort)))
			Expect(err).Should(Succeed())
			DeferCleanup(resp.Body.Close)
			Expect(resp).Should(HaveHTTPStatus(http.StatusOK))
		})
	})

	Describe("Server create", func() {
		var (
			cfg  config.Config
			cErr error
		)
		BeforeEach(func() {
			cfg = config.Config{}
			cErr = defaults.Set(&cfg)

			Expect(cErr).Should(Succeed())

			cfg.Upstreams.Groups = map[string][]config.Upstream{
				"default": {config.Upstream{Net: config.NetProtocolTcpUdp, Host: "1.1.1.1", Port: 53}},
			}
		})
		When("Server is created", func() {
			It("is created successfully", func() {
				_, err = NewServer(ctx, &cfg)

				Expect(err).Should(Succeed())
			})
		})

		When("EDNS options to pass on are configured", func() {
			It("names them in the configuration that it logs", func() {
				cfg.EDNS.ForwardOptions = []uint16{20292, 65001}

				captured := installLogRecorder()
				DeferCleanup(captured.uninstall)

				_, err = NewServer(ctx, &cfg)
				Expect(err).Should(Succeed())

				Expect(captured.messages()).Should(ContainElement(ContainSubstring("forward options = [20292 65001]")))
			})
		})

		It("refuses a non-loopback management listener without authentication", func() {
			cfg.Ports.Admin = config.ListenConfig{"0.0.0.0:0"}
			_, err := NewServer(ctx, &cfg)
			Expect(err).Should(MatchError(ContainSubstring("without authentication")))
		})

		It("defers management listener bind errors until startup", func() {
			reserved, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).Should(Succeed())
			DeferCleanup(func() { _ = reserved.Close() })
			address := reserved.Addr().String()
			cfg.Ports.DNS = config.ListenConfig{}
			cfg.Ports.HTTP = config.ListenConfig{"127.0.0.1:0"}
			cfg.Ports.Admin = config.ListenConfig{address}
			srv, err := NewServer(ctx, &cfg)
			Expect(err).Should(Succeed())
			errCh := make(chan error, 1)
			srv.Start(ctx, errCh)
			DeferCleanup(func() { Expect(srv.Stop(ctx)).Should(Succeed()) })
			Consistently(errCh, "100ms").ShouldNot(Receive())
			Expect(reserved.Close()).Should(Succeed())
			Eventually(func() bool {
				srv.httpMu.Lock()
				defer srv.httpMu.Unlock()
				for listener := range srv.servers {
					if listener.Addr().String() == address {
						return true
					}
				}

				return false
			}).Should(BeTrue())
		})

		It("serves HTTPS with only a management listener configured", func() {
			cfg.Ports = config.Ports{
				DNS: config.ListenConfig{}, Admin: config.ListenConfig{"127.0.0.1:0"}, DOHPath: "/dns-query",
			}
			Expect(cfg.Debug.Pprof).Should(BeFalse())
			srv, err := NewServer(ctx, &cfg)
			Expect(err).Should(Succeed())
			errCh := make(chan error, 1)
			go srv.Start(ctx, errCh)
			DeferCleanup(func() { Expect(srv.Stop(ctx)).Should(Succeed()) })
			Eventually(func() int {
				srv.httpMu.Lock()
				defer srv.httpMu.Unlock()

				return len(srv.servers)
			}).Should(Equal(1))
			response, err := adminClient.Get("https://" + firstHTTPListenerAddr(srv) + "/api/login")
			Expect(err).Should(Succeed())
			DeferCleanup(response.Body.Close)
			Expect(response.StatusCode).Should(Equal(http.StatusOK))
			Expect(response.TLS).ShouldNot(BeNil())
			Expect(srv.http3Server).Should(BeNil())
			response, err = adminClient.Get("https://" + firstHTTPListenerAddr(srv) + "/debug/pprof/cmdline")
			Expect(err).Should(Succeed())
			DeferCleanup(response.Body.Close)
			Expect(response.StatusCode).Should(Equal(http.StatusNotFound))
		})

		It("logs every listener with the same wording and its actual bound address", func() {
			capture := installLogRecorder()
			DeferCleanup(capture.uninstall)
			cfg.Ports = config.Ports{
				DNS: config.ListenConfig{":0"}, TLS: config.ListenConfig{":0"},
				Admin: config.ListenConfig{"127.0.0.1:0"}, HTTP: config.ListenConfig{":0"},
				HTTPS: config.ListenConfig{":0"}, DOHPath: "/dns-query",
			}
			cfg.HTTP3.Enable = true
			srv, err := NewServer(ctx, &cfg)
			Expect(err).Should(Succeed())
			errCh := make(chan error, 10)
			go srv.Start(ctx, errCh)
			DeferCleanup(func() { Expect(srv.Stop(ctx)).Should(Succeed()) })
			for _, name := range []string{"UDP", "TCP", "TCP-TLS", "ADMIN", "HTTP", "HTTPS", "HTTP3"} {
				Eventually(capture.messages).Should(ContainElement(
					HavePrefix(name + " server is up and running on address "),
				))
			}
			for _, message := range capture.messages() {
				_, address, started := strings.Cut(message, " server is up and running on address ")
				if !started {
					continue
				}
				host, port, err := net.SplitHostPort(address)
				Expect(err).Should(Succeed(), message)
				Expect(host).ShouldNot(BeEmpty(), message)
				Expect(port).ShouldNot(Equal("0"), message)
			}
			Expect(capture.messages()).ShouldNot(ContainElement(ContainSubstring("addr/port")))
		})

		DescribeTable("isolates HTTPS management from HTTP, HTTPS and HTTP/3 DoH", func(configuredCertificate bool) {
			cfg.Ports = config.Ports{
				DNS:     config.ListenConfig{},
				Admin:   config.ListenConfig{"127.0.0.1:0"},
				HTTP:    config.ListenConfig{"127.0.0.1:0"},
				HTTPS:   config.ListenConfig{"127.0.0.1:0"},
				DOHPath: "/dns-query",
			}
			cfg.HTTP3.Enable = true
			cfg.Debug.Pprof = true
			if configuredCertificate {
				tmpDir := NewTmpFolder("management-tls")
				cfg.CertFile = writeCertPem(tmpDir).Path
				cfg.KeyFile = writeKeyPem(tmpDir).Path
			}
			hash, err := auth.HashPassword([]byte(authTestPassword))
			Expect(err).Should(Succeed())
			cfg.Auth = config.Auth{Username: "admin", PasswordHash: hash}
			cfg.CustomDNS.Mapping = config.CustomDNSMapping{
				"isolated.test": {&dns.A{A: net.ParseIP("192.0.2.10")}},
			}
			srv, err := NewServer(ctx, &cfg)
			Expect(err).Should(Succeed())
			errCh := make(chan error, 10)
			go srv.Start(ctx, errCh)
			DeferCleanup(func() { Expect(srv.Stop(ctx)).Should(Succeed()) })
			transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
			DeferCleanup(transport.CloseIdleConnections)
			client := &http.Client{
				Transport: transport, Timeout: 5 * time.Second,
				CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
			}
			addresses := make(map[string]string)
			Eventually(func() int {
				srv.httpMu.Lock()
				defer srv.httpMu.Unlock()

				return len(srv.servers)
			}).Should(Equal(3))
			srv.httpMu.Lock()
			for listener, httpSrv := range srv.servers {
				scheme := "http://"
				if httpSrv.name != "http" {
					scheme = "https://"
				}
				addresses[httpSrv.name] = scheme + listener.Addr().String()
			}
			srv.httpMu.Unlock()
			Expect(addresses).Should(HaveLen(3))
			loginResponse, err := client.Post(addresses["admin"]+"/api/login", jsonContentType,
				strings.NewReader(`{"username":"admin","password":"`+authTestPassword+`"}`))
			Expect(err).Should(Succeed())
			DeferCleanup(loginResponse.Body.Close)
			Expect(loginResponse.StatusCode).Should(Equal(http.StatusOK))
			Expect(loginResponse.TLS).ShouldNot(BeNil())
			certificate := loginResponse.TLS.PeerCertificates[0].Raw
			if configuredCertificate {
				expected, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
				Expect(err).Should(Succeed())
				Expect(certificate).Should(Equal(expected.Certificate[0]))
			}
			Expect(loginResponse.Cookies()).Should(BeEmpty())
			var login authTestLogin
			Expect(json.NewDecoder(loginResponse.Body).Decode(&login)).Should(Succeed())
			browserRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, addresses["admin"]+"/api/login",
				strings.NewReader(`{"username":"admin","password":"`+authTestPassword+`"}`))
			Expect(err).Should(Succeed())
			browserRequest.Header.Set("Content-Type", jsonContentType)
			browserRequest.Header.Set("X-Brolly-Session", "cookie")
			browserRequest.Header.Set("X-Brolly-Csrf", "1")
			browserResponse, err := client.Do(browserRequest)
			Expect(err).Should(Succeed())
			DeferCleanup(browserResponse.Body.Close)
			Expect(browserResponse.StatusCode).Should(Equal(http.StatusNoContent))
			cookies := browserResponse.Cookies()
			Expect(cookies).Should(HaveLen(1))
			Expect(cookies[0].Secure).Should(BeTrue())
			Expect(cookies[0].HttpOnly).Should(BeTrue())
			for path, status := range map[string]int{
				"/": http.StatusOK, "/api/blocking/status": http.StatusOK, "/debug/pprof/": http.StatusOK,
			} {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, addresses["admin"]+path, nil)
				Expect(err).Should(Succeed())
				req.AddCookie(cookies[0])
				response, err := client.Do(req)
				Expect(err).Should(Succeed())
				DeferCleanup(response.Body.Close)
				Expect(response.StatusCode).Should(Equal(status), path)
			}
			plaintext, err := client.Get("http://" + strings.TrimPrefix(addresses["admin"], "https://") + "/api/login")
			Expect(err).Should(Succeed())
			DeferCleanup(plaintext.Body.Close)
			Expect(plaintext.StatusCode).Should(Equal(http.StatusBadRequest))
			Expect(plaintext.Header.Get("Set-Cookie")).Should(BeEmpty())
			for path, status := range map[string]int{
				"/": http.StatusOK, "/api/blocking/status": http.StatusOK,
				"/docs/openapi.yaml": http.StatusNotFound, "/debug/pprof/": http.StatusOK,
				"/dns-query": http.StatusNotFound,
			} {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, addresses["admin"]+path, nil)
				Expect(err).Should(Succeed())
				req.Header.Set("Authorization", "Bearer "+login.Token)
				response, err := client.Do(req)
				Expect(err).Should(Succeed())
				DeferCleanup(response.Body.Close)
				Expect(response.StatusCode).Should(Equal(status), path)
				Expect(response.Header.Get("Alt-Svc")).Should(BeEmpty())
			}
			h3Transport := &http3.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
			DeferCleanup(h3Transport.Close)
			h3Client := &http.Client{Transport: h3Transport, Timeout: 5 * time.Second}
			query, err := util.NewMsgWithQuestion("isolated.test.", A).Pack()
			Expect(err).Should(Succeed())
			for _, endpoint := range []struct {
				name   string
				url    string
				client *http.Client
			}{
				{name: "HTTP", url: addresses["http"], client: client},
				{name: "HTTPS", url: addresses["https"], client: client},
				{name: "HTTP/3", url: "https://" + srv.http3PacketConns[0].LocalAddr().String(), client: h3Client},
			} {
				for _, path := range []string{"/", "/login/", "/api/login", "/api/blocking/status", "/docs/openapi.yaml", "/debug/pprof/", "/dashboard/"} {
					response, err := endpoint.client.Get(endpoint.url + path)
					Expect(err).Should(Succeed())
					DeferCleanup(response.Body.Close)
					Expect(response.StatusCode).Should(Equal(http.StatusNotFound), endpoint.name+path)
					Expect(response.Header.Get("Set-Cookie")).Should(BeEmpty())
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodGet,
					endpoint.url+"/dns-query?dns="+base64.RawURLEncoding.EncodeToString(query), nil)
				Expect(err).Should(Succeed())
				req.Header.Set("Authorization", "Bearer invalid")
				req.Header.Set("Origin", "https://public-doh-client.test")
				response, err := endpoint.client.Do(req)
				Expect(err).Should(Succeed())
				DeferCleanup(response.Body.Close)
				Expect(response.StatusCode).Should(Equal(http.StatusOK), endpoint.name)
				Expect(response.Header.Get("Content-Type")).Should(Equal(dnsContentType))
				Expect(response.Header.Get("Access-Control-Allow-Origin")).Should(Equal("*"))
				if endpoint.name != "HTTP" {
					Expect(response.TLS).ShouldNot(BeNil())
					Expect(response.TLS.PeerCertificates[0].Raw).Should(Equal(certificate), endpoint.name)
				}
			}
		}, Entry("with a shared generated certificate", false), Entry("with shared certificate files", true))

		When("HTTP/3 is enabled with HTTPS addresses", func() {
			It("creates an http3Server and one packet conn per HTTPS address", func() {
				// Clear the default DNS port so Stop has no never-started
				// dns.Server to shut down.
				cfg.Ports.DNS = config.ListenConfig{}
				cfg.Ports.HTTPS = config.ListenConfig{"127.0.0.1:0", "127.0.0.1:0"}
				cfg.HTTP3.Enable = true

				srv, err := NewServer(ctx, &cfg)

				Expect(err).Should(Succeed())
				DeferCleanup(func() { _ = srv.Stop(ctx) })

				Expect(srv.http3Server).ShouldNot(BeNil())
				Expect(srv.http3PacketConns).To(HaveLen(2))
			})

			It("does not leak spurious errors when Stop closes after Serve has started", func() {
				cfg.Ports.DNS = config.ListenConfig{GetHostPort("127.0.0.1", dnsBasePort2)}
				cfg.Ports.HTTPS = config.ListenConfig{"127.0.0.1:0"}
				cfg.HTTP3.Enable = true

				srv, err := NewServer(ctx, &cfg)
				Expect(err).Should(Succeed())

				errCh := make(chan error, 10)
				go srv.Start(ctx, errCh)

				// Let the http3 Serve goroutine enter its Accept loop.
				Consistently(errCh, "200ms").ShouldNot(Receive())

				Expect(srv.Stop(ctx)).Should(Succeed())

				// Stop must close the http3 server before its UDP packet
				// conns; reverse order makes Serve return a non-sentinel
				// error that would land here.
				Consistently(errCh, "200ms").ShouldNot(Receive())
			})
		})

		When("HTTP/3 is enabled but no HTTPS address is configured", func() {
			It("logs a warning and leaves http3Server nil", func() {
				cfg.HTTP3.Enable = true

				logHook := installLogRecorder()
				DeferCleanup(logHook.uninstall)

				srv, err := NewServer(ctx, &cfg)

				Expect(err).Should(Succeed())
				Expect(srv.http3Server).Should(BeNil())
				Expect(srv.http3PacketConns).To(BeEmpty())

				Expect(logHook.messages()).Should(ContainElement(
					ContainSubstring("http3.enable is true but ports.https is empty"),
				))
			})
		})

		When("HTTP/3 is enabled together with proxyProtocol on https", func() {
			It("disables HTTP/3 and logs a warning", func() {
				// Clear the default DNS port so Stop has no never-started
				// dns.Server to shut down.
				cfg.Ports.DNS = config.ListenConfig{}
				cfg.Ports.HTTPS = config.ListenConfig{"127.0.0.1:0"}
				cfg.HTTP3.Enable = true
				cfg.Ports.ProxyProtocol = config.ProxyProtocolListeners{config.ProxyProtocolTypeHttps}

				logHook := installLogRecorder()
				DeferCleanup(logHook.uninstall)

				srv, err := NewServer(ctx, &cfg)

				Expect(err).Should(Succeed())
				DeferCleanup(func() { _ = srv.Stop(ctx) })

				Expect(srv.http3Server).Should(BeNil())
				Expect(srv.http3PacketConns).To(BeEmpty())

				Expect(logHook.messages()).Should(ContainElement(
					ContainSubstring("ports.proxyProtocol includes 'https'"),
				))
			})
		})

		When("HTTP/3 is disabled", func() {
			It("opens no UDP listeners even with HTTPS configured", func() {
				cfg.Ports.HTTPS = config.ListenConfig{"127.0.0.1:0"}

				srv, err := NewServer(ctx, &cfg)

				Expect(err).Should(Succeed())
				Expect(srv.http3Server).Should(BeNil())
				Expect(srv.http3PacketConns).To(BeEmpty())
			})
		})
	})

	Describe("Server start", Label("XX"), func() {
		When("Server start is called", func() {
			var (
				server  *Server
				errChan chan error
			)
			BeforeEach(func() {
				// create server
				server, err = NewServer(ctx, &config.Config{
					Upstreams: config.Upstreams{
						Groups: map[string][]config.Upstream{
							"default": {config.Upstream{Net: config.NetProtocolTcpUdp, Host: "4.4.4.4", Port: 53}},
						},
					},
					CustomDNS: config.CustomDNS{
						Mapping: config.CustomDNSMapping{
							"custom.lan": {&dns.A{A: net.ParseIP("192.168.178.55")}},
							"lan.home":   {&dns.A{A: net.ParseIP("192.168.178.56")}},
						},
					},
					Blocking: config.Blocking{BlockType: "zeroIp"},
					Ports: config.Ports{
						DNS:     config.ListenConfig{GetHostPort("127.0.0.1", dnsBasePort2)},
						DOHPath: "/dns-query",
					},
				})

				Expect(err).Should(Succeed())

				errChan = make(chan error, 10)
				// start server
				go server.Start(ctx, errChan)

				DeferCleanup(server.Stop)
			})
			It("start was called 2 times, start should fail", func() {
				Consistently(errChan, "1s").ShouldNot(Receive())

				// start again -> should fail
				server.Start(ctx, errChan)

				Eventually(errChan).Should(Receive(MatchError("server already started")))
			})
		})
	})
	Describe("Server stop", func() {
		It("cancels a pending HTTP bind without blocking another address", func() {
			blocker, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).Should(Succeed())
			DeferCleanup(func() { _ = blocker.Close() })
			address := blocker.Addr().String()
			cfg := &config.Config{Ports: config.Ports{HTTP: config.ListenConfig{address, "127.0.0.1:0"}}}
			httpSrv := newHTTPServer("http", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}), cfg)
			srv := &Server{
				cfg: cfg, servers: make(map[net.Listener]*httpServer),
				serverConfigs: map[string]*httpServer{"http": httpSrv},
			}
			errCh := make(chan error, 1)
			srv.Start(ctx, errCh)
			DeferCleanup(func() { _ = srv.Stop(ctx) })
			availableAddress := firstHTTPListenerAddr(srv)
			client := &http.Client{Timeout: time.Second}
			response, err := client.Get("http://" + availableAddress)
			Expect(err).Should(Succeed())
			Expect(response.StatusCode).Should(Equal(http.StatusOK))
			Expect(response.Body.Close()).Should(Succeed())

			stopCtx, cancel := context.WithTimeout(ctx, time.Second)
			DeferCleanup(cancel)
			Expect(srv.Stop(stopCtx)).Should(Succeed())
			Expect(errCh).Should(BeEmpty())
			Expect(blocker.Close()).Should(Succeed())
			for _, address := range []string{address, availableAddress} {
				rebound, err := net.Listen("tcp", address)
				Expect(err).Should(Succeed())
				DeferCleanup(func() { _ = rebound.Close() })
			}
		})

		It("stops safely when startup races with shutdown", func() {
			for i := range 20 {
				cfg := &config.Config{Ports: config.Ports{HTTP: config.ListenConfig{"127.0.0.1:0"}}}
				srv := &Server{
					cfg: cfg, servers: make(map[net.Listener]*httpServer),
					serverConfigs: map[string]*httpServer{"http": newHTTPServer("http", http.NotFoundHandler(), cfg)},
					dnsServers: []*dns.Server{
						{Net: networkTCP, Addr: "127.0.0.1:0", Handler: dns.NewServeMux()},
						{Net: networkUDP, Addr: "127.0.0.1:0", Handler: dns.NewServeMux()},
					},
				}
				errCh := make(chan error, 1)
				started := make(chan struct{})
				start := func() {
					srv.Start(ctx, errCh)
					close(started)
				}
				if i%2 == 0 {
					start()
				} else {
					go start()
				}
				stopCtx, cancel := context.WithTimeout(ctx, time.Second)
				stopErr := srv.Stop(stopCtx)
				cancel()
				Expect(stopErr).Should(Succeed())
				Eventually(started).Should(BeClosed())
				select {
				case err := <-errCh:
					Expect(err).Should(MatchError("server already stopped"))
				default:
				}
				for _, dnsSrv := range srv.dnsServers {
					if dnsSrv.Listener != nil {
						Expect(dnsSrv.Listener.Close()).Should(MatchError(net.ErrClosed))
					}
					if dnsSrv.PacketConn != nil {
						Expect(dnsSrv.PacketConn.Close()).Should(MatchError(net.ErrClosed))
					}
				}
			}
		})

		It("closes bound listeners even when a DNS server never started", func() {
			listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
			Expect(listenErr).Should(Succeed())
			DeferCleanup(func() { _ = listener.Close() })
			packetConn, listenErr := net.ListenPacket("udp", "127.0.0.1:0")
			Expect(listenErr).Should(Succeed())
			DeferCleanup(func() { _ = packetConn.Close() })
			flushErr := errors.New("final flush failed")
			res := &closingResolver{closeFn: func() error { return flushErr }}
			res.On("GetNext").Return(nil)
			srv := &Server{queryResolver: res, dnsServers: []*dns.Server{
				{Net: "tcp", Listener: listener},
				{Net: "udp", PacketConn: packetConn},
			}}
			Expect(errors.Is(srv.Stop(ctx), flushErr)).Should(BeTrue())
			rebound, listenErr := net.Listen("tcp", listener.Addr().String())
			Expect(listenErr).Should(Succeed())
			DeferCleanup(func() { _ = rebound.Close() })
			reboundPacket, listenErr := net.ListenPacket("udp", packetConn.LocalAddr().String())
			Expect(listenErr).Should(Succeed())
			DeferCleanup(func() { _ = reboundPacket.Close() })
		})

		It("passes the shutdown deadline to context-aware resolvers before using Close", func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			res := &contextClosingResolver{
				closeFn: func() error {
					Fail("Stop must prefer CloseContext")

					return nil
				},
				closeContextFn: func(received context.Context) error {
					Expect(received).Should(BeIdenticalTo(stopCtx))
					<-received.Done()

					return received.Err()
				},
			}
			res.On("GetNext").Return(nil)
			srv := &Server{queryResolver: res}
			Expect(errors.Is(srv.Stop(stopCtx), context.DeadlineExceeded)).Should(BeTrue())
		})

		It("drains HTTP requests before closing the resolver", func() {
			started := make(chan struct{})
			release := make(chan struct{}, 1)
			DeferCleanup(func() { close(release) })
			var handled atomic.Bool
			closed := make(chan struct{})
			res := &closingResolver{closeFn: func() error {
				close(closed)
				if !handled.Load() {
					return errors.New("resolver closed before the request finished")
				}

				return nil
			}}
			res.On("GetNext").Return(nil)
			cfg := &config.Config{Ports: config.Ports{HTTP: config.ListenConfig{"127.0.0.1:0"}}}
			httpSrv := newHTTPServer("http", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(started)
				<-release
				handled.Store(true)
				w.WriteHeader(http.StatusOK)
			}), cfg)
			DeferCleanup(func() { _ = httpSrv.inner.Close() })
			srv := &Server{
				cfg: cfg, servers: make(map[net.Listener]*httpServer),
				serverConfigs: map[string]*httpServer{"http": httpSrv}, queryResolver: res,
			}
			errs := make(chan error, 1)
			srv.Start(ctx, errs)
			address := firstHTTPListenerAddr(srv)
			response := make(chan error, 1)
			go func() {
				resp, requestErr := http.Get("http://" + address)
				if requestErr == nil {
					requestErr = resp.Body.Close()
				}
				response <- requestErr
			}()
			Eventually(started).Should(BeClosed())
			stopCtx, cancel := context.WithTimeout(ctx, time.Second)
			DeferCleanup(cancel)
			stopped := make(chan error, 1)
			go func() { stopped <- srv.Stop(stopCtx) }()
			Consistently(closed, "50ms").ShouldNot(BeClosed())
			release <- struct{}{}
			Eventually(response).Should(Receive(BeNil()))
			Eventually(stopped).Should(Receive(BeNil()))
			Expect(closed).Should(BeClosed())
			Consistently(errs, "50ms").ShouldNot(Receive())
		})

		It("returns resolver flush errors to the caller", func() {
			flushErr := errors.New("query log flush failed")
			res := &closingResolver{closeFn: func() error { return flushErr }}
			res.On("GetNext").Return(nil)
			srv := &Server{queryResolver: res}
			Expect(srv.Stop(ctx)).Should(MatchError(ContainSubstring(flushErr.Error())))
		})

		When("Stop is called", func() {
			var (
				server  *Server
				errChan chan error
			)
			BeforeEach(func() {
				// create server
				server, err = NewServer(ctx, &config.Config{
					Upstreams: config.Upstreams{
						Groups: map[string][]config.Upstream{
							"default": {config.Upstream{Net: config.NetProtocolTcpUdp, Host: "4.4.4.4", Port: 53}},
						},
					},
					CustomDNS: config.CustomDNS{
						Mapping: config.CustomDNSMapping{
							"custom.lan": {&dns.A{A: net.ParseIP("192.168.178.55")}},
							"lan.home":   {&dns.A{A: net.ParseIP("192.168.178.56")}},
						},
					},
					Blocking: config.Blocking{BlockType: "zeroIp"},
					Ports: config.Ports{
						DNS:     config.ListenConfig{GetHostPort("127.0.0.1", dnsBasePort2)},
						DOHPath: "/dns-query",
					},
				})

				Expect(err).Should(Succeed())

				errChan = make(chan error, 10)
			})
			It("stop was called 2 times, start should fail", func() {
				// start server
				go server.Start(ctx, errChan)

				// Wait for server to start successfully (no errors)
				Consistently(errChan, "200ms").ShouldNot(Receive())

				err = server.Stop(ctx)

				// stop server, should be ok
				Expect(err).Should(Succeed())

				// stop again, should raise error
				err = server.Stop(ctx)

				Expect(err).Should(HaveOccurred())
			})
		})
	})

	Describe("resolve client IP", func() {
		Context("UDP address", func() {
			It("should correct resolve client IP", func() {
				ip, protocol := resolveClientIPAndProtocol(&net.UDPAddr{IP: net.ParseIP("192.168.178.88")})
				Expect(ip).Should(Equal(net.ParseIP("192.168.178.88")))
				Expect(protocol).Should(Equal(model.RequestProtocolUDP))
			})
		})
		Context("TCP address", func() {
			It("should correct resolve client IP", func() {
				ip, protocol := resolveClientIPAndProtocol(&net.TCPAddr{IP: net.ParseIP("192.168.178.88")})
				Expect(ip).Should(Equal(net.ParseIP("192.168.178.88")))
				Expect(protocol).Should(Equal(model.RequestProtocolTCP))
			})
		})
		Context("unknown address type", func() {
			It("should return nil IP and UDP protocol", func() {
				ip, protocol := resolveClientIPAndProtocol(&net.UnixAddr{Name: "/tmp/test.sock", Net: "unix"})
				Expect(ip).Should(BeNil())
				Expect(protocol).Should(Equal(model.RequestProtocolUDP))
			})
		})
	})

	Describe("getMaxResponseSize", func() {
		Context("TCP protocol", func() {
			It("should return maximum DNS message size", func() {
				msg := new(dns.Msg)
				msg.SetQuestion("example.com.", dns.TypeA)

				req := &model.Request{
					Protocol: model.RequestProtocolTCP,
					Req:      msg,
				}

				size := getMaxResponseSize(req)
				Expect(size).Should(Equal(dns.MaxMsgSize)) // 65535 bytes
			})

			It("should ignore EDNS UDP size for TCP", func() {
				msg := new(dns.Msg)
				msg.SetQuestion("example.com.", dns.TypeA)
				msg.SetEdns0(1232, false) // Set EDNS UDP size

				req := &model.Request{
					Protocol: model.RequestProtocolTCP,
					Req:      msg,
				}

				size := getMaxResponseSize(req)
				Expect(size).Should(Equal(dns.MaxMsgSize)) // Should still return 65535, not 1232
			})
		})

		Context("UDP protocol with EDNS", func() {
			It("should return EDNS UDP size", func() {
				msg := new(dns.Msg)
				msg.SetQuestion("example.com.", dns.TypeA)
				msg.SetEdns0(1232, false)

				req := &model.Request{
					Protocol: model.RequestProtocolUDP,
					Req:      msg,
				}

				size := getMaxResponseSize(req)
				Expect(size).Should(Equal(1232))
			})

			It("should handle different EDNS buffer sizes", func() {
				msg := new(dns.Msg)
				msg.SetQuestion("example.com.", dns.TypeA)
				msg.SetEdns0(4096, false)

				req := &model.Request{
					Protocol: model.RequestProtocolUDP,
					Req:      msg,
				}

				size := getMaxResponseSize(req)
				Expect(size).Should(Equal(4096))
			})
		})

		Context("UDP protocol with an EDNS buffer size below 512", func() {
			It("should return minimum DNS message size", func() {
				msg := new(dns.Msg)
				msg.SetQuestion("example.com.", dns.TypeA)
				msg.SetEdns0(100, false)

				req := &model.Request{
					Protocol: model.RequestProtocolUDP,
					Req:      msg,
				}

				size := getMaxResponseSize(req)
				Expect(size).Should(Equal(dns.MinMsgSize)) // RFC 6891 section 6.2.3
			})
		})

		Context("UDP protocol without EDNS", func() {
			It("should return minimum DNS message size", func() {
				msg := new(dns.Msg)
				msg.SetQuestion("example.com.", dns.TypeA)

				req := &model.Request{
					Protocol: model.RequestProtocolUDP,
					Req:      msg,
				}

				size := getMaxResponseSize(req)
				Expect(size).Should(Equal(dns.MinMsgSize)) // 512 bytes
			})
		})
	})

	Describe("extractClientIDFromHost", func() {
		It("should extract client ID from hostname with id- prefix", func() {
			clientID := extractClientIDFromHost("id-client123.example.com")
			Expect(clientID).Should(Equal("client123"))
		})
		It("should return empty string if hostname does not start with id-", func() {
			clientID := extractClientIDFromHost("client123.example.com")
			Expect(clientID).Should(Equal(""))
		})
		It("should return empty string if hostname has id- prefix but no dot", func() {
			clientID := extractClientIDFromHost("id-client123")
			Expect(clientID).Should(Equal(""))
		})
		It("should return empty string for empty hostname", func() {
			clientID := extractClientIDFromHost("")
			Expect(clientID).Should(Equal(""))
		})
	})

	Describe("Query", func() {
		It("should resolve a query", func() {
			resp, err := sut.Query(ctx, "host.example.com", net.ParseIP("192.168.178.1"), "google.de.", dns.Type(dns.TypeA))
			Expect(err).Should(Succeed())
			Expect(resp).ShouldNot(BeNil())
			Expect(resp.Res.Answer).Should(BeDNSRecord("google.de.", A, "123.124.122.122"))
		})

		It("should resolve a query with client ID in host", func() {
			resp, err := sut.Query(ctx, "id-myclient.example.com", net.ParseIP("192.168.178.1"), "google.de.", dns.Type(dns.TypeA))
			Expect(err).Should(Succeed())
			Expect(resp).ShouldNot(BeNil())
		})
	})

	Describe("resolve with empty question", func() {
		It("should return format error for message without questions", func() {
			msg := new(dns.Msg)
			msg.Id = dns.Id()
			// No questions set

			ctx, req := newRequest(ctx, net.ParseIP("192.168.178.1"), "", model.RequestProtocolTCP, msg)
			resp, err := sut.resolve(ctx, req)
			Expect(err).Should(Succeed())
			Expect(resp.Res.Rcode).Should(Equal(dns.RcodeFormatError))
		})
	})

	Describe("client response normalization", func() {
		// The resolver chain mutates request.Req in place: ECS, DNSSEC, and the upstream EDNS0
		// buffer floor may add or enlarge an OPT record the client never sent, and the DNSSEC
		// resolver overwrites the DO bit. The response sent back must be normalized against what
		// the client itself asked for.
		var chainResponse *dns.Msg

		newServerWithChain := func(chain func(req *model.Request) *dns.Msg) *Server {
			m := NewMockChainedResolver(GinkgoT())
			m.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, req *model.Request) (*model.Response, error) {
					return &model.Response{Res: chain(req), RType: model.ResponseTypeRESOLVED, Reason: "RESOLVED"}, nil
				},
			)

			return &Server{
				queryResolver: m,
				cfg: &config.Config{Upstreams: config.Upstreams{
					Timeout: config.Duration(time.Second),
				}},
			}
		}

		// chainAddingEdns0 simulates a chain member adding EDNS0 to the request (like DNSSEC/ECS)
		// and an upstream echoing it in the response.
		chainAddingEdns0 := func(req *model.Request) *dns.Msg {
			req.Req.SetEdns0(4096, true)

			chainResponse.SetReply(req.Req)
			chainResponse.SetEdns0(4096, false)

			return chainResponse
		}

		// chainValidatingDNSSEC simulates the DNSSEC resolver: it sets the DO bit on the request
		// whatever the client asked for (a validating resolver must, per RFC 4035 section 3.2.1),
		// the upstream answers with the signatures, and validation sets the AD flag.
		chainValidatingDNSSEC := func(req *model.Request) *dns.Msg {
			req.Req.SetEdns0(4096, true)

			chainResponse.SetReply(req.Req)
			chainResponse.SetEdns0(4096, true)
			chainResponse.AuthenticatedData = true

			return chainResponse
		}

		// rr parses a record from its zone file presentation, failing the spec if it is invalid.
		rr := func(s string) dns.RR {
			record, err := dns.NewRR(s)
			Expect(err).Should(Succeed())

			return record
		}

		// rrsig returns a signature over the given record type, sized like a real ECDSA P-256
		// signature so the specs exercise realistic message sizes.
		rrsig := func(name, covered string) dns.RR {
			return rr(name + " 300 IN RRSIG " + covered +
				" 13 2 300 20260806185109 20260716185109 12345 example.com. " +
				"QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2d3h5ejAxMjM0NTY3ODk=")
		}

		// answerTypes returns the RR types of the response's answer section.
		answerTypes := func(res *dns.Msg) []uint16 {
			result := make([]uint16, 0, len(res.Answer))
			for _, record := range res.Answer {
				result = append(result, record.Header().Rrtype)
			}

			return result
		}

		BeforeEach(func() {
			var err error

			chainResponse, err = util.NewMsgWithAnswer("example.com.", 123, A, "1.2.3.4")
			Expect(err).Should(Succeed())
		})

		When("the client did not use EDNS0", func() {
			It("strips the OPT record added by the resolver chain from the response", func() {
				s := newServerWithChain(chainAddingEdns0)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP,
					util.NewMsgWithQuestion("example.com.", A))

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.IsEdns0()).Should(BeNil())
			})

			It("truncates the response to the client's 512 byte limit, not the chain's buffer size", func() {
				for i := range 40 {
					rr, err := dns.NewRR(fmt.Sprintf("example.com. 123 IN A 1.2.3.%d", i))
					Expect(err).Should(Succeed())
					chainResponse.Answer = append(chainResponse.Answer, rr)
				}

				s := newServerWithChain(chainAddingEdns0)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP,
					util.NewMsgWithQuestion("example.com.", A))

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.Len()).Should(BeNumerically("<=", dns.MinMsgSize))
				Expect(resp.Res.Truncated).Should(BeTrue())
			})
		})

		When("the client used EDNS0", func() {
			It("keeps the OPT record in the response", func() {
				s := newServerWithChain(chainAddingEdns0)

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(1232, false)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.IsEdns0()).ShouldNot(BeNil())
			})
		})

		When("the client used EDNS0 and the response has no OPT record", func() {
			// RFC 6891 section 6.1.1: cache hits are served without the OPT record, and a client
			// reads its absence as a server without EDNS0 support.
			It("adds an OPT record mirroring the DO bit", func() {
				s := newServerWithChain(func(req *model.Request) *dns.Msg {
					return chainResponse.SetReply(req.Req)
				})

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(1232, true)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.IsEdns0()).ShouldNot(BeNil())
				Expect(resp.Res.IsEdns0().Do()).Should(BeTrue())
				Expect(resp.Res.IsEdns0().UDPSize()).Should(BeNumerically(">", 0))
			})

			It("adds an OPT record with the DO bit clear when the client cleared it", func() {
				s := newServerWithChain(func(req *model.Request) *dns.Msg {
					return chainResponse.SetReply(req.Req)
				})

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(1232, false)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.IsEdns0()).ShouldNot(BeNil())
				Expect(resp.Res.IsEdns0().Do()).Should(BeFalse())
				Expect(resp.Res.IsEdns0().UDPSize()).Should(BeNumerically(">", 0))
			})
		})

		When("the response carries an OPT record brolly added itself", func() {
			// util.SetEdns0Option, which the EDE resolver uses on cache hits and blocked answers,
			// leaves the class field zero. RFC 6891 section 6.2.4 makes a peer read that as 512.
			It("advertises a usable buffer size instead of zero", func() {
				s := newServerWithChain(func(req *model.Request) *dns.Msg {
					res := chainResponse.SetReply(req.Req)
					util.SetEdns0Option(res, &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeCachedError})

					return res
				})

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(1232, true)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.IsEdns0()).ShouldNot(BeNil())
				Expect(resp.Res.IsEdns0().Do()).Should(BeTrue())
				Expect(resp.Res.IsEdns0().UDPSize()).Should(BeNumerically(">", 0))
			})
		})

		When("the client sent a DNS Cookie", func() {
			// Brolly doesn't implement DNS Cookies (RFC 7873): it can neither produce a Server
			// Cookie of its own nor validate one a client returns. An upstream's cookie must
			// therefore not reach the client, and the client's cookie must not reach an upstream.
			const (
				clientCookie = "0102030405060708"
				serverCookie = "1112131415161718"
			)

			var upstreamRequest *dns.Msg

			// chainWithUpstreamCookie records the request as the chain saw it and answers like a
			// cookie-supporting upstream.
			chainWithUpstreamCookie := func(req *model.Request) *dns.Msg {
				upstreamRequest = req.Req.Copy()

				res := chainResponse.SetReply(req.Req)
				res.SetEdns0(4096, false)
				util.SetEdns0Option(res, &dns.EDNS0_COOKIE{
					Code: dns.EDNS0COOKIE, Cookie: clientCookie + serverCookie,
				})

				return res
			}

			resolveWithCookie := func(udpSize uint16, do bool) *model.Response {
				s := newServerWithChain(chainWithUpstreamCookie)

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(udpSize, do)
				util.SetEdns0Option(clientMsg, &dns.EDNS0_COOKIE{Code: dns.EDNS0COOKIE, Cookie: clientCookie})

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())

				return resp
			}

			BeforeEach(func() {
				upstreamRequest = nil
			})

			It("removes the upstream's COOKIE option from the response", func() {
				resp := resolveWithCookie(1232, false)

				Expect(resp.Res).ShouldNot(HaveEdnsOption(dns.EDNS0COOKIE))
				Expect(resp.Res.IsEdns0()).ShouldNot(BeNil())
			})

			It("does not forward the client's COOKIE option upstream", func() {
				resolveWithCookie(1232, false)

				Expect(upstreamRequest).ShouldNot(BeNil())
				Expect(upstreamRequest).ShouldNot(HaveEdnsOption(dns.EDNS0COOKIE))
			})

			It("keeps the OPT record sent upstream when the cookie was the only option", func() {
				resolveWithCookie(1232, true)

				Expect(upstreamRequest).ShouldNot(BeNil())
				Expect(upstreamRequest.IsEdns0()).ShouldNot(BeNil())
				Expect(upstreamRequest.IsEdns0().Do()).Should(BeTrue())
				Expect(upstreamRequest.IsEdns0().UDPSize()).Should(BeNumerically("==", 1232))
			})
		})

		When("the client and the upstream sent EDNS options", func() {
			// An OPT record is between two hosts (RFC 6891 section 6.1.1). Of the client's options
			// those reach an upstream that their RFC sends on: DAU, DHU and N3U (RFC 6975) and, in
			// a DNSKEY query, the key tag (RFC 8145). Of an upstream's, extended DNS errors (RFC
			// 8914) reach the client. What else passes is what edns.forwardOptions names. The
			// client subnet (8) is left to the ecs settings, and the reply has the server's own.
			var upstreamRequest *dns.Msg

			// options returns an option of every code of the IANA registry that is assigned, and
			// of some that are not
			options := func() []dns.EDNS0 {
				var all []dns.EDNS0

				for code := uint16(1); code <= 27; code++ {
					if code == dns.EDNS0SUBNET {
						all = append(all, &dns.EDNS0_SUBNET{
							Code: code, Family: 1, SourceNetmask: 24, Address: net.ParseIP("192.0.2.0").To4(),
						})

						continue
					}

					all = append(all, &dns.EDNS0_LOCAL{Code: code, Data: []byte{1}})
				}

				for _, code := range []uint16{20292, 26946, dns.EDNS0LOCALSTART} {
					all = append(all, &dns.EDNS0_LOCAL{Code: code, Data: []byte{1}})
				}

				return all
			}

			codesOf := func(msg *dns.Msg) []uint16 {
				options := msg.IsEdns0().Option
				codes := make([]uint16, 0, len(options))

				for _, option := range options {
					codes = append(codes, option.Option())
				}

				return codes
			}

			chainWithUpstreamOptions := func(req *model.Request) *dns.Msg {
				upstreamRequest = req.Req.Copy()
				res := chainResponse.SetReply(req.Req)
				res.SetEdns0(4096, false)
				res.IsEdns0().Option = options()

				return res
			}

			resolveWithOptions := func(s *Server, qType dns.Type) *dns.Msg {
				clientMsg := util.NewMsgWithQuestion("example.com.", qType)
				clientMsg.SetEdns0(1232, false)
				clientMsg.IsEdns0().Option = options()

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolTCP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())

				return resp.Res
			}

			It("sends on those of the client's and passes on those of the upstream's that their RFC lets through", func() {
				reply := resolveWithOptions(newServerWithChain(chainWithUpstreamOptions), A)

				Expect(codesOf(upstreamRequest)).Should(Equal([]uint16{
					dns.EDNS0DAU, dns.EDNS0DHU, dns.EDNS0N3U, dns.EDNS0SUBNET,
				}))
				Expect(codesOf(reply)).Should(Equal([]uint16{dns.EDNS0EDE, dns.EDNS0SUBNET}))
			})

			It("sends the key tag of a DNSKEY query on", func() {
				resolveWithOptions(newServerWithChain(chainWithUpstreamOptions), dns.Type(dns.TypeDNSKEY))

				Expect(codesOf(upstreamRequest)).Should(Equal([]uint16{
					dns.EDNS0DAU, dns.EDNS0DHU, dns.EDNS0N3U, dns.EDNS0SUBNET, util.Edns0KeyTag,
				}))
			})

			It("passes the options that edns.forwardOptions names in both directions", func() {
				s := newServerWithChain(chainWithUpstreamOptions)
				s.cfg.EDNS.ForwardOptions = []uint16{dns.EDNS0LOCALSTART, 20292}

				reply := resolveWithOptions(s, A)

				Expect(codesOf(upstreamRequest)).Should(Equal([]uint16{
					dns.EDNS0DAU, dns.EDNS0DHU, dns.EDNS0N3U, dns.EDNS0SUBNET, 20292, dns.EDNS0LOCALSTART,
				}))
				Expect(codesOf(reply)).Should(Equal([]uint16{dns.EDNS0EDE, 20292, dns.EDNS0LOCALSTART, dns.EDNS0SUBNET}))
			})

			// RFC 6891 section 6.1.1: an OPT record is not forwarded, so no field of the upstream's
			// record goes on: its payload size, its version, its flags, a second record
			Context("when the upstream's response has two OPT records of its own", func() {
				chainWithTwoRecords := func(req *model.Request) *dns.Msg {
					res := chainWithUpstreamOptions(req)
					res.IsEdns0().SetUDPSize(1232)
					res.IsEdns0().Hdr.Ttl = 0x0101_8040 // an extended RCODE, version 1, DO and a flag without a name
					res.Extra = append(res.Extra, dns.Copy(res.IsEdns0()))

					return res
				}

				It("gives the response the one OPT record of the server", func() {
					reply := resolveWithOptions(newServerWithChain(chainWithTwoRecords), A)

					Expect(reply.Extra).Should(HaveLen(1))
					Expect(reply.IsEdns0().UDPSize()).Should(BeNumerically("==", dns.DefaultMsgSize))
					Expect(reply.IsEdns0().Hdr.Ttl).Should(BeZero())
					Expect(codesOf(reply)).Should(Equal([]uint16{dns.EDNS0EDE, dns.EDNS0SUBNET}))
				})

				It("gives the response none for a client that did not use EDNS0", func() {
					_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolTCP,
						util.NewMsgWithQuestion("example.com.", A))

					resp, err := newServerWithChain(chainWithTwoRecords).resolve(ctx, req)
					Expect(err).Should(Succeed())
					Expect(resp.Res.Extra).Should(BeEmpty())
				})
			})
		})

		When("the response is longer than the client takes", func() {
			// RFC 8914 section 3: "servers SHOULD truncate messages by dropping EDE options before
			// dropping other data from packets. Implementations SHOULD set the truncation bit when
			// dropping EDE options." The OPT record itself stays (RFC 6891 section 7).
			const named = dns.EDNS0LOCALSTART

			extendedError := func(octets int) *dns.EDNS0_EDE {
				return &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeNetworkError, ExtraText: strings.Repeat("e", octets)}
			}

			// chainWith returns a chain whose reply, a new message each time, has rcode and the given options
			chainWith := func(rcode int, options ...dns.EDNS0) func(*model.Request) *dns.Msg {
				return func(req *model.Request) *dns.Msg {
					res := chainResponse.Copy().SetRcode(req.Req, rcode)
					res.SetEdns0(4096, false)
					res.IsEdns0().Option = append([]dns.EDNS0{}, options...)

					return res
				}
			}

			// resolveOver returns the reply to a query with an OPT record of size and options that
			// came over protocol, and its length on the wire
			resolveOver := func(
				s *Server, protocol model.RequestProtocol, size uint16, options ...dns.EDNS0,
			) (*dns.Msg, int) {
				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(size, false)
				clientMsg.IsEdns0().Option = options

				_, req := newRequest(ctx, net.ParseIP("192.0.2.1"), "", protocol, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())

				packed, err := resp.Res.Pack()
				Expect(err).Should(Succeed())

				return resp.Res, len(packed)
			}

			DescribeTable("has its extended errors over UDP only if it is no longer with them, and the TC bit without them",
				func(size uint16, most, fits int) {
					failure := func(octets int) *Server {
						chainResponse.Answer = nil

						return newServerWithChain(chainWith(dns.RcodeServerFailure, extendedError(octets)))
					}

					reply, length := resolveOver(failure(fits), model.RequestProtocolUDP, size)
					Expect(length).Should(Equal(most))
					Expect(util.GetEdns0Option[*dns.EDNS0_EDE](reply)).Should(Equal(extendedError(fits)))
					Expect(reply.Truncated).Should(BeFalse())

					reply, length = resolveOver(failure(fits+1), model.RequestProtocolUDP, size)
					Expect(length).Should(BeNumerically("<", most))
					Expect(reply.Rcode).Should(Equal(dns.RcodeServerFailure))
					Expect(reply.IsEdns0()).ShouldNot(BeNil())
					Expect(reply.IsEdns0().Option).Should(BeEmpty())
					Expect(reply.Truncated).Should(BeTrue())

					// over TCP, where the client asks next, they are all there
					reply, _ = resolveOver(failure(fits+1), model.RequestProtocolTCP, size)
					Expect(util.GetEdns0Option[*dns.EDNS0_EDE](reply)).Should(Equal(extendedError(fits + 1)))
					Expect(reply.Truncated).Should(BeFalse())
				},
				Entry("512 octets", uint16(512), 512, 466),
				Entry("1232 octets", uint16(1232), 1232, 1186),
				Entry("less than 512 octets, which are 512 (RFC 6891 section 6.2.3)", uint16(100), 512, 466),
			)

			It("loses its extended errors before a record of its answer, and none if compression makes it fit", func() {
				// withAnswers returns a server whose reply has that many records and an extended error
				withAnswers := func(records int) *Server {
					for i := len(chainResponse.Answer); i < records; i++ {
						chainResponse.Answer = append(chainResponse.Answer, rr(fmt.Sprintf("example.com. 123 IN A 192.0.2.%d", i)))
					}

					return newServerWithChain(chainWith(dns.RcodeSuccess, extendedError(100)))
				}

				reply, length := resolveOver(withAnswers(20), model.RequestProtocolUDP, 512)
				Expect(length).Should(BeNumerically("<=", 512))
				Expect(reply.Answer).Should(HaveLen(20))
				Expect(util.GetEdns0Option[*dns.EDNS0_EDE](reply)).Should(Equal(extendedError(100)))
				Expect(reply.Truncated).Should(BeFalse())

				reply, length = resolveOver(withAnswers(24), model.RequestProtocolUDP, 512)
				Expect(length).Should(BeNumerically("<=", 512))
				Expect(reply.Answer).Should(HaveLen(24))
				Expect(reply.IsEdns0().Option).Should(BeEmpty())
				Expect(reply.Truncated).Should(BeTrue())
			})

			It("keeps the client subnet, which a reply mirrors", func() {
				chainResponse.Answer = nil
				subnet := &dns.EDNS0_SUBNET{
					Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24, Address: net.ParseIP("198.51.100.0").To4(),
				}

				s := newServerWithChain(chainWith(dns.RcodeServerFailure, extendedError(600)))

				reply, length := resolveOver(s, model.RequestProtocolUDP, 512, subnet)
				Expect(length).Should(BeNumerically("<=", 512))
				Expect(reply.IsEdns0().Option).Should(Equal([]dns.EDNS0{subnet}))
				Expect(reply.Truncated).Should(BeTrue())
			})

			// RFC 2181 section 9: "The TC bit should not be set merely because some extra information
			// could have been included, but there was insufficient room."
			It("loses an option that edns.forwardOptions names too, with the TC bit only for an extended error", func() {
				option := &dns.EDNS0_LOCAL{Code: named, Data: make([]byte, 600)}

				s := newServerWithChain(chainWith(dns.RcodeSuccess, option))
				s.cfg.EDNS.ForwardOptions = []uint16{named}

				reply, length := resolveOver(s, model.RequestProtocolUDP, 512, &dns.EDNS0_LOCAL{Code: named, Data: []byte{1}})
				Expect(length).Should(BeNumerically("<=", 512))
				Expect(reply.Answer).Should(HaveLen(1))
				Expect(reply.IsEdns0().Option).Should(BeEmpty())
				Expect(reply.Truncated).Should(BeFalse())

				reply, _ = resolveOver(s, model.RequestProtocolTCP, 512, &dns.EDNS0_LOCAL{Code: named, Data: []byte{1}})
				Expect(reply.IsEdns0().Option).Should(Equal([]dns.EDNS0{option}))
				Expect(reply.Truncated).Should(BeFalse())

				s = newServerWithChain(chainWith(dns.RcodeSuccess, option, extendedError(10)))
				s.cfg.EDNS.ForwardOptions = []uint16{named}

				reply, length = resolveOver(s, model.RequestProtocolUDP, 512, &dns.EDNS0_LOCAL{Code: named, Data: []byte{1}})
				Expect(length).Should(BeNumerically("<=", 512))
				Expect(reply.Answer).Should(HaveLen(1))
				Expect(reply.IsEdns0().Option).Should(BeEmpty())
				Expect(reply.Truncated).Should(BeTrue())
			})
		})

		When("the client left the DO bit clear", func() {
			// RFC 4035 section 3.2.1: the DNSSEC records the chain requested upstream on the
			// client's behalf must not be added to the response of a client that didn't ask.
			It("strips the DNSSEC records and mirrors the cleared DO bit", func() {
				chainResponse.Answer = append(chainResponse.Answer, rrsig("example.com.", "A"))

				s := newServerWithChain(chainValidatingDNSSEC)

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(4096, false)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(answerTypes(resp.Res)).Should(Equal([]uint16{dns.TypeA}))
				Expect(resp.Res.IsEdns0().Do()).Should(BeFalse())
			})

			It("strips the DNSSEC records for a client that didn't use EDNS0 at all", func() {
				chainResponse.Answer = append(chainResponse.Answer, rrsig("example.com.", "A"))

				s := newServerWithChain(chainValidatingDNSSEC)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP,
					util.NewMsgWithQuestion("example.com.", A))

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(answerTypes(resp.Res)).Should(Equal([]uint16{dns.TypeA}))
				Expect(resp.Res.IsEdns0()).Should(BeNil())
			})

			It("clears the AD flag set by validation", func() {
				s := newServerWithChain(chainValidatingDNSSEC)

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(4096, false)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.AuthenticatedData).Should(BeFalse())
			})

			It("keeps a DNSSEC type the query explicitly asked for, without its signature", func() {
				chainResponse.Answer = []dns.RR{
					rr("example.com. 3600 IN DNSKEY 256 3 13 a2V5"),
					rrsig("example.com.", "DNSKEY"),
				}

				s := newServerWithChain(chainValidatingDNSSEC)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP,
					util.NewMsgWithQuestion("example.com.", dns.Type(dns.TypeDNSKEY)))

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(answerTypes(resp.Res)).Should(Equal([]uint16{dns.TypeDNSKEY}))
			})

			It("strips DNSSEC records the chain returns without validating them", func() {
				// The chain can carry signatures without the DNSSEC resolver being involved at
				// all: the cache is keyed on qtype and name only, so an entry a DO client
				// populated is served to every other client of that name.
				chainResponse.Answer = append(chainResponse.Answer, rrsig("example.com.", "A"))

				s := newServerWithChain(chainAddingEdns0)

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(4096, false)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(answerTypes(resp.Res)).Should(Equal([]uint16{dns.TypeA}))
			})

			It("keeps everything for an ANY query", func() {
				// RFC 3225 section 3: security records matching an ANY query are included whether
				// or not the DO bit was set
				chainResponse.Answer = append(chainResponse.Answer, rrsig("example.com.", "A"))

				s := newServerWithChain(chainValidatingDNSSEC)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP,
					util.NewMsgWithQuestion("example.com.", dns.Type(dns.TypeANY)))

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(answerTypes(resp.Res)).Should(Equal([]uint16{dns.TypeA, dns.TypeRRSIG}))
			})

			It("keeps a signed answer within the client's 512 byte limit instead of truncating it", func() {
				chainResponse.Answer = nil
				for i := range 5 {
					chainResponse.Answer = append(chainResponse.Answer,
						rr(fmt.Sprintf("example.com. 123 IN A 1.2.3.%d", i)),
						rrsig("example.com.", "A"))
				}

				// premise: carrying the signatures would push the answer past the 512 bytes a
				// client without EDNS0 accepts, and Truncate would drop records and set TC
				signed := chainResponse.Copy()
				signed.SetQuestion("example.com.", dns.TypeA)
				Expect(signed.Len()).Should(BeNumerically(">", dns.MinMsgSize))

				s := newServerWithChain(chainValidatingDNSSEC)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP,
					util.NewMsgWithQuestion("example.com.", A))

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.Truncated).Should(BeFalse())
				Expect(resp.Res.Answer).Should(HaveLen(5))
			})
		})

		When("the client set the DO bit", func() {
			It("returns the DNSSEC records, the AD flag and the DO bit", func() {
				chainResponse.Answer = append(chainResponse.Answer, rrsig("example.com.", "A"))

				s := newServerWithChain(chainValidatingDNSSEC)

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.SetEdns0(4096, true)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(answerTypes(resp.Res)).Should(Equal([]uint16{dns.TypeA, dns.TypeRRSIG}))
				Expect(resp.Res.AuthenticatedData).Should(BeTrue())
				Expect(resp.Res.IsEdns0().Do()).Should(BeTrue())
			})
		})

		When("the client set only the AD bit", func() {
			// RFC 6840 section 5.7: setting AD asks for the validation result, not for the DNSSEC
			// records themselves.
			It("keeps the AD flag but still strips the DNSSEC records", func() {
				chainResponse.Answer = append(chainResponse.Answer, rrsig("example.com.", "A"))

				s := newServerWithChain(chainValidatingDNSSEC)

				clientMsg := util.NewMsgWithQuestion("example.com.", A)
				clientMsg.AuthenticatedData = true

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, clientMsg)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(answerTypes(resp.Res)).Should(Equal([]uint16{dns.TypeA}))
				Expect(resp.Res.AuthenticatedData).Should(BeTrue())
			})
		})
	})

	Describe("response compression", func() {
		newServerWithResponse := func(res *dns.Msg) *Server {
			m := NewMockChainedResolver(GinkgoT())
			m.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, req *model.Request) (*model.Response, error) {
					res.SetReply(req.Req)

					return &model.Response{Res: res, RType: model.ResponseTypeRESOLVED, Reason: "RESOLVED"}, nil
				},
			)

			return &Server{
				queryResolver: m,
				cfg: &config.Config{Upstreams: config.Upstreams{
					Timeout: config.Duration(time.Second),
				}},
			}
		}

		When("the response fits the client buffer uncompressed", func() {
			It("still compresses the answer name", func() {
				res, err := util.NewMsgWithAnswer("example.com.", 123, A, "1.2.3.4")
				Expect(err).Should(Succeed())

				s := newServerWithResponse(res)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP,
					util.NewMsgWithQuestion("example.com.", A))

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())

				packed, err := resp.Res.Pack()
				Expect(err).Should(Succeed())
				// DNS header (12 bytes) + question (17 bytes), then the answer owner name.
				Expect(packed[29:31]).Should(Equal([]byte{0xc0, 0x0c}))
			})
		})

		When("the response does not fit the client buffer uncompressed", func() {
			It("keeps compression enabled so Pack can shrink the message", func() {
				res := new(dns.Msg)
				for i := range 20 {
					rr, err := dns.NewRR(fmt.Sprintf("example.com. 123 IN A 1.2.3.%d", i))
					Expect(err).Should(Succeed())
					res.Answer = append(res.Answer, rr)
				}

				s := newServerWithResponse(res)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP,
					util.NewMsgWithQuestion("example.com.", A))

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				Expect(resp.Res.Compress).Should(BeTrue())
				// guard the scenario: the message must fit *because* of compression, not by
				// being truncated — otherwise this would also pass on the truncated path.
				Expect(resp.Res.Truncated).Should(BeFalse())
			})
		})

		When("the response fits the client buffer uncompressed but exceeds 512 bytes", func() {
			// A forwarder in front of brolly advertises its own (large) EDNS0 buffer, so the
			// buffer we truncate against is not the one the real client behind it uses. Sending
			// such an answer uncompressed makes the forwarder truncate it for its 512-byte
			// clients, which costs them the whole answer section.
			It("compresses it so a forwarder can relay it to a 512-byte client", func() {
				res := new(dns.Msg)
				for i := range 20 {
					rr, err := dns.NewRR(fmt.Sprintf("example.com. 123 IN A 1.2.3.%d", i))
					Expect(err).Should(Succeed())
					res.Answer = append(res.Answer, rr)
				}

				s := newServerWithResponse(res)

				query := util.NewMsgWithQuestion("example.com.", A)
				query.SetEdns0(1232, false)

				_, req := newRequest(ctx, net.ParseIP("1.2.3.4"), "", model.RequestProtocolUDP, query)

				resp, err := s.resolve(ctx, req)
				Expect(err).Should(Succeed())
				// guard the scenario: it fits the advertised 1232 uncompressed, so Truncate
				// leaves the answer complete and sees no reason to compress.
				Expect(resp.Res.Truncated).Should(BeFalse())
				Expect(resp.Res.Answer).Should(HaveLen(20))

				// guard the scenario: the answer must not fit 512 bytes on its own, otherwise
				// this passes without the response ever needing compression.
				uncompressed := resp.Res.Copy()
				uncompressed.Compress = false
				Expect(uncompressed.Len()).Should(BeNumerically(">", dns.MinMsgSize))

				packed, err := resp.Res.Pack()
				Expect(err).Should(Succeed())
				Expect(len(packed)).Should(BeNumerically("<=", dns.MinMsgSize))
			})
		})
	})

	Describe("secureHeadersMiddleware", func() {
		It("should set security headers for TLS requests", func() {
			handler := secureHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			req, err := http.NewRequest(http.MethodGet, "/", nil)
			Expect(err).Should(Succeed())
			req.TLS = &tls.ConnectionState{} // simulate TLS request

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			Expect(rr.Header().Get("Strict-Transport-Security")).Should(Equal("max-age=63072000"))
			Expect(rr.Header().Get("X-Frame-Options")).Should(Equal("DENY"))
			Expect(rr.Header().Get("X-Content-Type-Options")).Should(Equal("nosniff"))
			Expect(rr.Header().Get("X-XSS-Protection")).Should(Equal("1; mode=block"))
		})

		It("should not set security headers for non-TLS requests", func() {
			handler := secureHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			req, err := http.NewRequest(http.MethodGet, "/", nil)
			Expect(err).Should(Succeed())

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			Expect(rr.Header().Get("Strict-Transport-Security")).Should(BeEmpty())
		})
	})

	Describe("self-signed certificate creation", func() {
		var (
			cfg  config.Config
			cErr error
		)
		BeforeEach(func() {
			cErr = defaults.Set(&cfg)

			Expect(cErr).Should(Succeed())

			cfg.Upstreams.Groups = map[string][]config.Upstream{
				"default": {config.Upstream{Net: config.NetProtocolTcpUdp, Host: "1.1.1.1", Port: 53}},
			}
		})

		It("should create self-signed certificate if key/cert files are not provided", func() {
			cfg.KeyFile = ""
			cfg.CertFile = ""
			cfg.Ports = config.Ports{
				HTTPS: []string{":0"},
			}

			sut, err := newTLSConfig(&cfg)
			Expect(err).Should(Succeed())
			Expect(sut.Certificates).ShouldNot(BeEmpty())
		})
	})

	DescribeTable("normalizes error replies against the original client query",
		func(edns, do, rd, panics bool) {
			m := NewMockChainedResolver(GinkgoT())
			m.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, req *model.Request) (*model.Response, error) {
					util.RemoveEdns0Record(req.Req)
					req.Req.SetEdns0(4096, !do)
					req.Req.RecursionDesired = !rd
					if panics {
						panic("synthetic resolver panic")
					}

					return nil, errors.New("synthetic resolver error")
				},
			).Once()
			s := &Server{queryResolver: m, cfg: &config.Config{Upstreams: config.Upstreams{
				Timeout: config.Duration(time.Second),
			}}}
			msg := util.NewMsgWithQuestion("example.com.", A)
			msg.RecursionDesired = rd
			if edns {
				msg.SetEdns0(1232, do)
			}
			request := &model.Request{Req: msg, Protocol: model.RequestProtocolUDP}
			writer := httptest.NewRecorder()
			Expect(s.handleReq(ctx, request, httpMsgWriter{rw: writer})).Should(Succeed())
			reply := new(dns.Msg)
			Expect(reply.Unpack(writer.Body.Bytes())).Should(Succeed())
			Expect(reply.Rcode).Should(Equal(dns.RcodeServerFailure))
			Expect(reply.RecursionAvailable).Should(BeTrue())
			Expect(reply.AuthenticatedData).Should(BeFalse())
			if edns {
				Expect(reply.IsEdns0()).ShouldNot(BeNil())
				Expect(reply.IsEdns0().Do()).Should(Equal(do))
			} else {
				Expect(reply.IsEdns0()).Should(BeNil())
			}
		},
		Entry("EDNS with DO", true, true, true, false),
		Entry("EDNS without DO", true, false, true, false),
		Entry("without EDNS", false, false, true, false),
		Entry("without recursion", false, false, false, false),
		Entry("recovered panic", true, true, true, true))

	Describe("Rate-limited request handling", func() {
		It("writes no response when resolver returns ErrRateLimited", func() {
			w := &countingMsgWriter{}

			m := NewMockChainedResolver(GinkgoT())
			m.EXPECT().Resolve(mock.Anything, mock.Anything).Return(nil, model.ErrRateLimited)

			s := &Server{
				queryResolver: m,
				cfg: &config.Config{Upstreams: config.Upstreams{
					Timeout: config.Duration(time.Second),
				}},
			}
			req := &model.Request{
				Req:      util.NewMsgWithQuestion("example.com.", A),
				Protocol: model.RequestProtocolUDP,
				ClientIP: net.ParseIP("1.2.3.4"),
			}
			Expect(s.handleReq(context.Background(), req, w)).Should(MatchError(model.ErrRateLimited))
			Expect(w.writes).Should(BeZero())
		})
	})
})

func requestServer(ctx context.Context, request *dns.Msg) *dns.Msg {
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp", GetHostPort("", dnsBasePort))
	Expect(err).NotTo(HaveOccurred())
	defer conn.Close()

	msg, err := request.Pack()
	Expect(err).NotTo(HaveOccurred())
	_, err = conn.Write(msg)
	Expect(err).NotTo(HaveOccurred())

	out := make([]byte, 1024)

	n, err := conn.Read(out)
	Expect(err).NotTo(HaveOccurred())
	response := new(dns.Msg)
	Expect(response.Unpack(out[:n])).To(Succeed())

	return response
}

func newProxyProtocolTestServer(ctx context.Context, configurePorts func(*config.Ports)) *Server {
	cfg := config.Config{}
	Expect(defaults.Set(&cfg)).Should(Succeed())
	cfg.Upstreams.Groups = map[string][]config.Upstream{
		"default": {config.Upstream{Net: config.NetProtocolTcpUdp, Host: "1.1.1.1", Port: 53}},
	}
	cfg.Ports.DNS = config.ListenConfig{}
	cfg.Ports.HTTP = config.ListenConfig{}
	cfg.Ports.HTTPS = config.ListenConfig{}
	cfg.Ports.TLS = config.ListenConfig{}
	cfg.Ports.DOHPath = "/dns-query"
	configurePorts(&cfg.Ports)

	srv, err := NewServer(ctx, &cfg)
	Expect(err).Should(Succeed())

	queryResolver := srv.queryResolver
	errChan := make(chan error, 10)
	go srv.Start(ctx, errChan)
	DeferCleanup(func() {
		srv.queryResolver = queryResolver
		Expect(srv.Stop(ctx)).Should(Succeed())
	})
	Consistently(errChan, "200ms").ShouldNot(Receive())

	return srv
}

func firstHTTPListenerAddr(srv *Server) string {
	var address string
	Eventually(func() bool {
		srv.httpMu.Lock()
		defer srv.httpMu.Unlock()
		for listener := range srv.servers {
			address = listener.Addr().String()

			return true
		}

		return false
	}).Should(BeTrue())

	return address
}

func proxyProtocolLine(srcIP, dstIP net.IP) string {
	return fmt.Sprintf("PROXY TCP4 %s %s 12345 443\r\n", srcIP, dstIP)
}

type countingMsgWriter struct {
	writes int
}

func (w *countingMsgWriter) WriteMsg(*dns.Msg) error {
	w.writes++

	return nil
}

func writeCertPem(tmpDir *TmpFolder) *TmpFile {
	return tmpDir.CreateStringFile("cert.pem",
		"-----BEGIN CERTIFICATE-----",
		"MIICMzCCAZygAwIBAgIRAJCCrDTGEtZfRpxDY1KAoswwDQYJKoZIhvcNAQELBQAw",
		"EjEQMA4GA1UEChMHQWNtZSBDbzAgFw03MDAxMDEwMDAwMDBaGA8yMDg0MDEyOTE2",
		"MDAwMFowEjEQMA4GA1UEChMHQWNtZSBDbzCBnzANBgkqhkiG9w0BAQEFAAOBjQAw",
		"gYkCgYEA4mEaF5yWYYrTfMgRXdBpgGnqsHIADQWlw7BIJWD/gNp+fgp4TUZ/7ggV",
		"rrvRORvRFjw14avd9L9EFP7XLi8ViU3uoE1UWI32MlrKqLbGNCXyUIApIoqlbRg6",
		"iErxIk5+ChzFuysQOx01S2yv/ML6dx7NOGHs1S38MUzRZtcXBH8CAwEAAaOBhjCB",
		"gzAOBgNVHQ8BAf8EBAMCAqQwEwYDVR0lBAwwCgYIKwYBBQUHAwEwDwYDVR0TAQH/",
		"BAUwAwEB/zAdBgNVHQ4EFgQUslNI6tYIv909RttHaZVMS/u/VYYwLAYDVR0RBCUw",
		"I4IJbG9jYWxob3N0hwR/AAABhxAAAAAAAAAAAAAAAAAAAAABMA0GCSqGSIb3DQEB",
		"CwUAA4GBAJ2gRpQHr5Qj7dt26bYVMdN4JGXTsvjbVrJfKI0VfPGJ+SUY/uTVBUeX",
		"+Cwv4DFEPBlNx/lzuUkwmRaExC4/w81LWwxe5KltYsjyJuYowiUbLZ6tzLaQ9Bcx",
		"jxClAVvgj90TGYOwsv6ESOX7GWteN1FlD3+jk7vefjFagaKKFYR9",
		"-----END CERTIFICATE-----")
}

func writeKeyPem(tmpDir *TmpFolder) *TmpFile {
	return tmpDir.CreateStringFile("key.pem",
		"-----BEGIN PRIVATE KEY-----",
		"MIICeAIBADANBgkqhkiG9w0BAQEFAASCAmIwggJeAgEAAoGBAOJhGheclmGK03zI",
		"EV3QaYBp6rByAA0FpcOwSCVg/4Dafn4KeE1Gf+4IFa670Tkb0RY8NeGr3fS/RBT+",
		"1y4vFYlN7qBNVFiN9jJayqi2xjQl8lCAKSKKpW0YOohK8SJOfgocxbsrEDsdNUts",
		"r/zC+ncezThh7NUt/DFM0WbXFwR/AgMBAAECgYEA1exixstPhI+2+OTrHFc1S4dL",
		"oz+ncqbSlZEBLGl0KWTQQfVM5+FmRR7Yto1/0lLKDBQL6t0J2x3fjWOhHmCaHKZA",
		"VAvZ8+OKxwofih3hlO0tGCB8szUJygp2FAmd0rOUqvPQ+PTohZEUXyDaB8MOIbX+",
		"qoo7g19+VlbyKqmM8HkCQQDs4GQJwEn7GXKllSMyOfiYnjQM2pwsqO0GivXkH+p3",
		"+h5KDp4g3O4EbmbrvZyZB2euVsBjW3pFMu+xPXuOXf91AkEA9KfC7LGLD2OtLmrM",
		"iCZAqHlame+uEEDduDmqjTPnNKUWVeRtYKMF5Hltbeo1jMXMSbVZ+fRWKfQ+HAhQ",
		"xjFJowJAV6U7PqRoe0FSO1QwXrA2fHnk9nCY4qlqckZObyckAVqJhIteFPjKFNeo",
		"u0dAPxsPUOGGc/zwA9Sx/ZmrMuUy1QJBALl7bqawO/Ng6G0mfwZBqgeQaYYHVnnw",
		"E6iV353J2eHpvzNDSUFYlyEOhk4soIindSf0m9CK08Be8a+jBkocF+0CQQC+Hi7L",
		"kZV1slpW82BxYIhs9Gb0OQgK8SsI4aQPTFGUarQXXAm4eRqBO0kaG+jGX6TtW353",
		"EHK784GIxwVXKej/",
		"-----END PRIVATE KEY-----")
}
