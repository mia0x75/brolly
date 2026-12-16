package resolver

import (
	"context"
	"errors"
	"fmt"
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

func TestConditionalFallbackUsesParentContext(t *testing.T) {
	for _, tc := range []struct {
		name         string
		parentState  string
		empty        bool
		wantFallback bool
	}{
		{"child deadline with live parent", "live", false, true},
		{"canceled parent", "canceled", false, false},
		{"expired parent", "expired", false, false},
		{"empty response after parent cancel", "canceled", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch tc.parentState {
			case "canceled":
				cancel()
			case "expired":
				var stop context.CancelFunc
				ctx, stop = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer stop()
			}
			mapped := &mockResolver{ResolveFn: func(ctx context.Context, req *Request) (*Response, error) {
				if tc.empty {
					return &Response{Res: new(dns.Msg).SetReply(req.Req)}, nil
				}
				child, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer stop()

				return nil, fmt.Errorf("upstream child: %w", child.Err())
			}}
			mapped.On("Resolve", mock.Anything).Return(nil, nil)
			fallbackCalls := 0
			fallback := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
				fallbackCalls++
				require.Equal(t, "host.source.example.", req.Req.Question[0].Name)

				return &Response{Res: new(dns.Msg).SetReply(req.Req), RType: ResponseTypeRESOLVED}, nil
			}}
			fallback.On("Resolve", mock.Anything).Return(nil, nil)
			cfg := config.ConditionalUpstream{
				Rewrite: map[string]string{"source.example": "target.example"}, FallbackUpstream: true,
			}
			resolver := &ConditionalUpstreamResolver{configurable: withConfig(&cfg), typed: withType("conditional_upstream"), mapping: map[string]Resolver{"target.example": mapped}}
			Chain(resolver, fallback)
			request := newRequest("host.source.example.", A)
			_, err := resolver.Resolve(ctx, request)
			if tc.wantFallback || tc.empty {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ctx.Err())
			}
			require.Equal(t, tc.wantFallback, fallbackCalls == 1)
			require.Equal(t, "host.source.example.", request.Req.Question[0].Name)
		})
	}
}

func TestConditionalUpstreamStrictUsesOnlyHealthyPrimary(t *testing.T) {
	var backupQueries atomic.Int32
	primaryHandler := dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		if req.Question[0].Name == "host.strict.example." {
			time.Sleep(20 * time.Millisecond)
		}
		msg, err := util.NewMsgWithAnswer(req.Question[0].Name, 60, A, "192.0.2.1")
		if err == nil {
			msg.SetReply(req)
			_ = w.WriteMsg(msg)
		}
	})
	backupHandler := dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		if req.Question[0].Name == "host.strict.example." {
			backupQueries.Add(1)
		}
		msg, err := util.NewMsgWithAnswer(req.Question[0].Name, 60, A, "192.0.2.2")
		if err == nil {
			msg.SetReply(req)
			_ = w.WriteMsg(msg)
		}
	})
	primary := startBudgetUpstream(t, primaryHandler, primaryHandler)
	backup := startBudgetUpstream(t, backupHandler, backupHandler)
	cfg := defaultUpstreamsConfig
	cfg.Strategy = config.UpstreamStrategyStrict
	cfg.Timeout = config.Duration(time.Second)
	cfg.Init.Strategy = config.InitStrategyFast
	resolver, err := NewConditionalUpstreamResolver(t.Context(), config.ConditionalUpstream{
		Mapping: config.ConditionalUpstreamMapping{Upstreams: map[string][]config.Upstream{"strict.example": {primary, backup}}},
	}, cfg, systemResolverBootstrap)
	require.NoError(t, err)
	response, err := resolver.Resolve(t.Context(), newRequest("host.strict.example.", A))
	require.NoError(t, err)
	require.EqualValues(t, 0, backupQueries.Load(), "strict conditional forwarding must leave a healthy primary's backup idle")
	require.Equal(t, "192.0.2.1", response.Res.Answer[0].(*dns.A).A.String())
}

var _ = Describe("ConditionalUpstreamResolver", Label("conditionalResolver"), func() {
	var (
		sut       *ConditionalUpstreamResolver
		sutConfig config.ConditionalUpstream

		m *mockResolver

		ctx      context.Context
		cancelFn context.CancelFunc
	)

	Describe("Type", func() {
		It("follows conventions", func() {
			expectValidResolverType(sut)
		})
	})

	BeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)

		fbTestUpstream := NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
			response, _ = util.NewMsgWithAnswer(request.Question[0].Name, 123, A, "123.124.122.122")

			return response
		})

		otherTestUpstream := NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
			response, _ = util.NewMsgWithAnswer(request.Question[0].Name, 250, A, "192.192.192.192")

			return response
		})

		dotTestUpstream := NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
			response, _ = util.NewMsgWithAnswer(request.Question[0].Name, 223, A, "168.168.168.168")

			return response
		})

		tldTestUpstream := NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
			response, _ = util.NewMsgWithAnswer(request.Question[0].Name, 321, A, "10.10.10.10")

			return response
		})

		refuseTestUpstream := NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
			response = new(dns.Msg)
			response.Rcode = dns.RcodeRefused
			// question section in response should be empty
			request.Question = make([]dns.Question, 0)

			return response
		})

		sutConfig = config.ConditionalUpstream{
			Mapping: config.ConditionalUpstreamMapping{
				Upstreams: map[string][]config.Upstream{
					"fritz.box":      {fbTestUpstream.Start()},
					"other.box":      {otherTestUpstream.Start()},
					"refused.domain": {refuseTestUpstream.Start()},
					"xyz":            {tldTestUpstream.Start()},
					".":              {dotTestUpstream.Start()},
				},
			},
		}
	})

	JustBeforeEach(func() {
		sut, _ = NewConditionalUpstreamResolver(ctx, sutConfig, defaultUpstreamsConfig, systemResolverBootstrap)
		m = &mockResolver{}
		m.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
		sut.Next(m)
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
	})

	Describe("Resolve conditional DNS queries via defined DNS server", func() {
		When("conditional resolver returns error code", func() {
			It("Should be returned without changes", func() {
				Expect(sut.Resolve(ctx, newRequest("refused.domain.", A))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeCONDITIONAL),
							HaveReason("CONDITIONAL"),
							HaveReturnCode(dns.RcodeRefused),
						),
					)

				// no call to next resolver
				Expect(m.Calls).Should(BeEmpty())
			})
		})
		When("Query is exact equal defined condition in mapping", func() {
			Context("first mapping entry", func() {
				It("Should resolve the IP of conditional DNS", func() {
					Expect(sut.Resolve(ctx, newRequest("fritz.box.", A))).
						Should(
							SatisfyAll(
								BeDNSRecord("fritz.box.", A, "123.124.122.122"),
								HaveTTL(BeNumerically("==", 123)),
								HaveResponseType(ResponseTypeCONDITIONAL),
								HaveReason("CONDITIONAL"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// no call to next resolver
					Expect(m.Calls).Should(BeEmpty())
				})
			})
			Context("last mapping entry", func() {
				It("Should resolve the IP of conditional DNS", func() {
					Expect(sut.Resolve(ctx, newRequest("other.box.", A))).
						Should(
							SatisfyAll(
								BeDNSRecord("other.box.", A, "192.192.192.192"),
								HaveTTL(BeNumerically("==", 250)),
								HaveResponseType(ResponseTypeCONDITIONAL),
								HaveReason("CONDITIONAL"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
					// no call to next resolver
					Expect(m.Calls).Should(BeEmpty())
				})
			})
		})
		When("Query is a subdomain of defined condition in mapping", func() {
			It("Should resolve the IP of subdomain", func() {
				Expect(sut.Resolve(ctx, newRequest("test.fritz.box.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("test.fritz.box.", A, "123.124.122.122"),
							HaveTTL(BeNumerically("==", 123)),
							HaveResponseType(ResponseTypeCONDITIONAL),
							HaveReason("CONDITIONAL"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				// no call to next resolver
				Expect(m.Calls).Should(BeEmpty())
			})
		})
		When("Query is a subdomain of a TLD in mapping", func() {
			DescribeTable("resolves via the TLD upstream", func(name string) {
				Expect(sut.Resolve(ctx, newRequest(name, A))).
					Should(
						SatisfyAll(
							BeDNSRecord(name, A, "10.10.10.10"),
							HaveTTL(BeNumerically("==", 321)),
							HaveResponseType(ResponseTypeCONDITIONAL),
							HaveReason("CONDITIONAL"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				// no call to next resolver
				Expect(m.Calls).Should(BeEmpty())
			},
				Entry("one label below the TLD", "foo.xyz."),
				Entry("several labels below the TLD", "a.b.xyz."),
			)
		})
		When("Query is not fqdn and . condition is defined in mapping", func() {
			DescribeTable("resolves via the unqualified-name upstream", func(name string) {
				Expect(sut.Resolve(ctx, newRequest(name, A))).
					Should(
						SatisfyAll(
							BeDNSRecord(name, A, "168.168.168.168"),
							HaveTTL(BeNumerically("==", 223)),
							HaveResponseType(ResponseTypeCONDITIONAL),
							HaveReason("CONDITIONAL"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				// no call to next resolver
				Expect(m.Calls).Should(BeEmpty())
			},
				Entry("unqualified hostname", "test."),
				Entry("TLD name remains unqualified", "xyz."),
			)
		})
	})
	Describe("Delegation to next resolver", func() {
		When("Query doesn't match defined mapping", func() {
			It("should delegate to next resolver", func() {
				Expect(sut.Resolve(ctx, newRequest("google.com.", A))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				m.AssertExpectations(GinkgoT())
			})
		})
	})

	When("upstream is invalid", func() {
		It("succeeds with bootstrap resolver during construction", func() {
			b := newTestBootstrap(ctx, &dns.Msg{Rcode: dns.RcodeServerFailure})

			upstreamsCfg := defaultUpstreamsConfig
			upstreamsCfg.Init.Strategy = config.InitStrategyFailOnError

			sutConfig := config.ConditionalUpstream{
				Mapping: config.ConditionalUpstreamMapping{
					Upstreams: map[string][]config.Upstream{
						".": {config.Upstream{Host: "example.com"}},
					},
				},
			}

			// Conditional upstreams should always succeed during construction to ensure
			// they remain available even when default upstreams are unreachable.
			r, err := NewConditionalUpstreamResolver(ctx, sutConfig, upstreamsCfg, b)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(r).ShouldNot(BeNil())
		})
	})

	Describe("Domain rewriting", func() {
		BeforeEach(func() {
			sutConfig.Rewrite = map[string]string{
				"source.test": "fritz.box",
			}

			// Recreate resolver with rewrite configuration
			sut, _ = NewConditionalUpstreamResolver(ctx, sutConfig, defaultUpstreamsConfig, systemResolverBootstrap)
			m = &mockResolver{}
			m.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
			sut.Next(m)
		})

		When("request matches rewrite rule and conditional mapping", func() {
			It("should rewrite subdomain and resolve via conditional upstream", func() {
				// www.source.test -> www.fritz.box (which has conditional upstream)
				Expect(sut.Resolve(ctx, newRequest("www.source.test.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.source.test.", A, "123.124.122.122"),
							HaveTTL(BeNumerically("==", 123)),
							HaveResponseType(ResponseTypeCONDITIONAL),
							HaveReason("CONDITIONAL"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// no call to next resolver
				Expect(m.Calls).Should(BeEmpty())
			})

			It("should preserve original domain name in response", func() {
				resp, err := sut.Resolve(ctx, newRequest("www.source.test.", A))
				Expect(err).ShouldNot(HaveOccurred())

				// Question should have original name, not rewritten name
				Expect(resp.Res.Question[0].Name).Should(Equal("www.source.test."))
				// Answer should have original name, not rewritten name
				Expect(resp.Res.Answer[0].Header().Name).Should(Equal("www.source.test."))
			})
		})

		When("the mapped upstream has no answer and fallbackUpstream is set", func() {
			BeforeEach(func() {
				emptyUpstream := NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
					response = new(dns.Msg)
					response.SetReply(request)

					return response
				})

				sutConfig.FallbackUpstream = true
				sutConfig.Mapping.Upstreams["empty.box"] = []config.Upstream{emptyUpstream.Start()}
				sutConfig.Rewrite = map[string]string{"source.test": "empty.box"}
			})

			It("should ask the next resolver with the original name", func() {
				var seen *string

				m, seen = newRecordingResolver(A, "192.192.192.192")
				sut.Next(m)

				Expect(sut.Resolve(ctx, newRequest("www.source.test.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.source.test.", A, "192.192.192.192"),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				Expect(*seen).Should(Equal("www.source.test."))
			})
		})

		When("the mapped upstream fails and fallbackUpstream is set", func() {
			BeforeEach(func() {
				sutConfig.FallbackUpstream = true
				sutConfig.Mapping.Upstreams["broken.box"] = []config.Upstream{NewBrokenUDPUpstreamServer()}
				sutConfig.Rewrite = map[string]string{"source.test": "broken.box"}
			})

			It("should ask the next resolver with the original name", func() {
				var seen *string

				m, seen = newRecordingResolver(A, "192.192.192.192")
				sut.Next(m)

				Expect(sut.Resolve(ctx, newRequest("www.source.test.", A))).
					Should(HaveResponseType(ResponseTypeRESOLVED))

				Expect(*seen).Should(Equal("www.source.test."))
			})
		})

		When("the mapped upstream fails and fallbackUpstream is not set", func() {
			BeforeEach(func() {
				sutConfig.Mapping.Upstreams["broken.box"] = []config.Upstream{NewBrokenUDPUpstreamServer()}
				sutConfig.Rewrite = map[string]string{"source.test": "broken.box"}
			})

			It("should return the error", func() {
				_, err := sut.Resolve(ctx, newRequest("www.source.test.", A))
				Expect(err).Should(HaveOccurred())
				Expect(m.Calls).Should(BeEmpty())
			})
		})

		When("the mapped upstream has no answer and fallbackUpstream is not set", func() {
			BeforeEach(func() {
				emptyUpstream := NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) (response *dns.Msg) {
					response = new(dns.Msg)
					response.SetReply(request)

					return response
				})

				sutConfig.Mapping.Upstreams["empty.box"] = []config.Upstream{emptyUpstream.Start()}
				sutConfig.Rewrite = map[string]string{"source.test": "empty.box"}
			})

			It("should return the empty answer and not ask the next resolver", func() {
				Expect(sut.Resolve(ctx, newRequest("www.source.test.", A))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeCONDITIONAL),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				Expect(m.Calls).Should(BeEmpty())
			})
		})

		When("the rewritten name matches no conditional mapping", func() {
			BeforeEach(func() {
				sutConfig.Rewrite = map[string]string{"source.test": "nomatch.example"}
			})

			It("should ask the next resolver with the original name", func() {
				var seen *string

				m, seen = newRecordingResolver(A, "192.192.192.192")
				sut.Next(m)

				Expect(sut.Resolve(ctx, newRequest("www.source.test.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.source.test.", A, "192.192.192.192"),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				Expect(*seen).Should(Equal("www.source.test."))
				Expect(m.Calls).Should(HaveLen(1))
			})
		})

		When("the next resolver fails for a rewritten query", func() {
			BeforeEach(func() {
				sutConfig.Rewrite = map[string]string{"source.test": "nomatch.example"}
			})

			It("should restore the original request before returning", func() {
				m = &mockResolver{}
				m.On("Resolve", mock.Anything).Return(nil, errors.New("next resolver failed"))
				sut.Next(m)

				request := newRequest("www.source.test.", A)

				_, err := sut.Resolve(ctx, request)
				Expect(err).Should(HaveOccurred())
				Expect(request.Req.Question[0].Name).Should(Equal("www.source.test."))
			})
		})

		When("request does not match rewrite rule but matches conditional mapping", func() {
			It("should not rewrite and resolve via conditional upstream", func() {
				// Direct request to fritz.box (no rewrite)
				Expect(sut.Resolve(ctx, newRequest("fritz.box.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("fritz.box.", A, "123.124.122.122"),
							HaveTTL(BeNumerically("==", 123)),
							HaveResponseType(ResponseTypeCONDITIONAL),
							HaveReason("CONDITIONAL"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// no call to next resolver
				Expect(m.Calls).Should(BeEmpty())
			})
		})
	})
})
