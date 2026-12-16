package resolver

import (
	"context"
	"errors"
	"net"
	"slices"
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
	"gopkg.in/yaml.v2"
)

func TestCustomDNSZonePreservesCanonicalOwnerRecords(t *testing.T) {
	var parsed config.ZoneFileDNS
	require.NoError(t, yaml.UnmarshalStrict([]byte(`|
  Service.test. 60 IN A 192.0.2.1
  sERVICE.test. 120 IN AAAA 2001:db8::1
`), &parsed))
	for _, tc := range []struct {
		name string
		zone config.ZoneFileDNS
	}{
		{name: "YAML", zone: parsed},
		{name: "programmatic", zone: config.ZoneFileDNS{RRs: config.CustomDNSMapping{
			"Service.test.": {&dns.A{A: net.ParseIP("192.0.2.1"), Hdr: dns.RR_Header{Ttl: 60}}},
			"sERVICE.test":  {&dns.AAAA{AAAA: net.ParseIP("2001:db8::1"), Hdr: dns.RR_Header{Ttl: 120}}},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, upstream := newCustomDNSClientResolver(t, config.CustomDNS{
				CustomTTL: config.Duration(5 * time.Minute), FilterUnmappedTypes: true,
				Mapping: config.CustomDNSMapping{"SERVICE.TEST": {
					&dns.A{A: net.ParseIP("192.0.2.9")},
					&dns.AAAA{AAAA: net.ParseIP("2001:db8::9")},
				}},
				Zone: tc.zone,
				ClientMapping: config.CustomDNSClientMapping{
					"laptop": {"sErVice.test.": {&dns.A{A: net.ParseIP("192.0.2.2")}}},
					"phone":  {"SERVICE.test": {&dns.A{A: net.ParseIP("192.0.2.3")}}},
				},
			})
			for _, query := range []struct {
				name, client, want string
				qtype              uint16
				ttl                uint32
			}{
				{name: "global A", qtype: dns.TypeA, want: "192.0.2.1", ttl: 60},
				{name: "global AAAA", qtype: dns.TypeAAAA, want: "2001:db8::1", ttl: 120},
				{name: "client override", client: "laptop", qtype: dns.TypeA, want: "192.0.2.2", ttl: 300},
				{name: "client replaces all types", client: "laptop", qtype: dns.TypeAAAA},
				{name: "other client", client: "phone", qtype: dns.TypeA, want: "192.0.2.3", ttl: 300},
				{name: "unmatched client", client: "tablet", qtype: dns.TypeA, want: "192.0.2.1", ttl: 60},
			} {
				t.Run(query.name, func(t *testing.T) {
					request := &Request{
						Req: util.NewMsgWithQuestion("SERVICE.TEST.", dns.Type(query.qtype)), ClientNames: []string{query.client},
					}
					response, err := r.Resolve(t.Context(), request)
					require.NoError(t, err)
					if query.want == "" {
						require.Equal(t, ResponseTypeCUSTOMDNS, response.RType)
						require.Empty(t, response.Res.Answer)
					} else {
						requireCustomDNSClientRecord(t, response, "SERVICE.TEST.", query.qtype, query.want, query.ttl)
					}
				})
			}
			require.Equal(t, []string{"service.test"}, r.LookupReverse(net.ParseIP("192.0.2.1")))
			require.Equal(t, []string{"service.test"}, r.LookupReverse(net.ParseIP("2001:db8::1")))
			require.Empty(t, r.LookupReverse(net.ParseIP("192.0.2.9")))
			require.Empty(t, r.LookupReverse(net.ParseIP("2001:db8::9")))
			upstream.AssertNotCalled(t, "Resolve", mock.Anything)
		})
	}
}

var _ = Describe("CustomDNSResolver", func() {
	It("matches parent domains only at real label boundaries", func(ctx context.Context) {
		custom := NewCustomDNSResolver(config.CustomDNS{Mapping: config.CustomDNSMapping{
			"foo.bar": {&dns.A{A: net.ParseIP("192.0.2.1")}},
		}})
		fallback := NewCustomDNSResolver(config.CustomDNS{Mapping: config.CustomDNSMapping{
			`evil\.foo.bar`: {&dns.A{A: net.ParseIP("192.0.2.2")}},
		}})
		Chain(custom, fallback)
		for _, tc := range []struct{ name, want string }{
			{"sub.foo.bar.", "192.0.2.1"},
			{`evil\.foo.bar.`, "192.0.2.2"},
		} {
			response, err := custom.Resolve(ctx, &Request{
				Req: util.NewMsgWithQuestion(tc.name, dns.Type(dns.TypeA)),
			})
			Expect(err).Should(Succeed())
			Expect(response.Res.Answer).Should(HaveLen(1))
			answer, ok := response.Res.Answer[0].(*dns.A)
			Expect(ok).Should(BeTrue())
			Expect(answer.A.String()).Should(Equal(tc.want))
		}
	})

	var (
		TTL     = uint32(time.Now().Second())
		zoneTTL = uint32(time.Now().Second() * 2)

		sut *CustomDNSResolver
		m   *mockResolver
		cfg config.CustomDNS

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

		zoneHdr := dns.RR_Header{Ttl: zoneTTL}

		newRR := func(s string) dns.RR {
			rr, err := dns.NewRR(s)
			Expect(err).ShouldNot(HaveOccurred())

			return rr
		}

		cfg = config.CustomDNS{
			Mapping: config.CustomDNSMapping{
				"custom.domain": {&dns.A{A: net.ParseIP("192.168.143.123")}},
				"ip6.domain":    {&dns.AAAA{AAAA: net.ParseIP("2001:0db8:85a3:0000:0000:8a2e:0370:7334")}},
				"multiple.ips": {
					&dns.A{A: net.ParseIP("192.168.143.123")},
					&dns.A{A: net.ParseIP("192.168.143.125")},
					&dns.AAAA{AAAA: net.ParseIP("2001:0db8:85a3:0000:0000:8a2e:0370:7334")},
				},
			},
			Zone: config.ZoneFileDNS{
				RRs: config.CustomDNSMapping{
					"example.zone.":    {&dns.A{A: net.ParseIP("1.2.3.4"), Hdr: zoneHdr}},
					"cname.domain.":    {&dns.CNAME{Target: "custom.domain", Hdr: zoneHdr}},
					"cname.ip6.":       {&dns.CNAME{Target: "ip6.domain", Hdr: zoneHdr}},
					"cname.example.":   {&dns.CNAME{Target: "example.com", Hdr: zoneHdr}},
					"cname.recursive.": {&dns.CNAME{Target: "cname.recursive", Hdr: zoneHdr}},
					"srv.":             {&dns.SRV{Priority: 0, Weight: 5, Port: 12345, Target: "service", Hdr: zoneHdr}},
					"txt.":             {&dns.TXT{Txt: []string{"space", "separated", "value"}, Hdr: zoneHdr}},
					"mx.domain.":       {&dns.MX{Mx: "mx.domain", Hdr: zoneHdr}},
					// A name that carries a supported record next to a type custom DNS
					// cannot answer from.
					"unsupported.mixed.": {
						newRR("unsupported.mixed. 3600 IN A 5.6.7.8"),
						newRR(`unsupported.mixed. 3600 IN CAA 0 issue "ca.example.net"`),
					},
					"https.zone.": {
						newRR("https.zone. 3600 IN A 192.168.1.10"),
						newRR(`https.zone. 1800 IN HTTPS 1 . alpn="h3,h2" ipv4hint=192.168.1.10`),
						newRR(`https.zone. 1800 IN HTTPS 2 alt.https.zone. alpn="h2" port=8443`),
					},
					"alias.zone.": {
						newRR("alias.zone. 3600 IN HTTPS 0 pool.svc.example."),
					},
					"_dns.resolver.zone.": {
						newRR(`_dns.resolver.zone. 3600 IN SVCB 1 dns.resolver.zone. alpn="dot" port=853`),
					},
					// A regular zone apex, which normally carries SOA and NS records.
					"apex.zone.": {
						newRR("apex.zone. 3600 IN SOA ns1.apex.zone. hostmaster.apex.zone. 1 7200 3600 1209600 3600"),
						newRR("apex.zone. 3600 IN NS ns1.apex.zone."),
						newRR("apex.zone. 3600 IN A 9.9.9.9"),
					},
					"ns.zone.": {
						newRR("ns.zone. 3600 IN NS ns1.ns.zone."),
						newRR("ns.zone. 3600 IN A 10.0.0.1"),
					},
				},
			},
			CustomTTL:           config.Duration(time.Duration(TTL) * time.Second),
			FilterUnmappedTypes: true,
		}
	})

	JustBeforeEach(func() {
		sut = NewCustomDNSResolver(cfg)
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

	Describe("Resolving custom name via CustomDNSResolver", func() {
		When("The parent context has an error ", func() {
			It("should return the error", func() {
				cancelledCtx, cancel := context.WithCancel(context.Background())
				cancel()

				_, err := sut.Resolve(cancelledCtx, newRequest("custom.domain.", A))

				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("context canceled"))
			})
		})
		When("Creating the IP response returns an error ", func() {
			It("should return the error", func() {
				createAnswerMock := func(_ dns.Question, _ net.IP, _ uint32) (dns.RR, error) {
					return nil, errors.New("create answer error")
				}

				sut.CreateAnswerFromQuestion(createAnswerMock)

				_, err := sut.Resolve(ctx, newRequest("custom.domain.", A))

				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("create answer error"))
			})
		})
		When("The forward request returns an error ", func() {
			It("should return the error if the error occurs when checking ipv4 forward addresses", func() {
				err := errors.New("forward error")
				m = &mockResolver{}

				m.On("Resolve", mock.Anything).Return(nil, err)

				sut.Next(m)
				_, err = sut.Resolve(ctx, newRequest("cname.example.", A))

				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("forward error"))
			})
			It("should return the error if the error occurs when checking ipv6 forward addresses", func() {
				err := errors.New("forward error")
				m = &mockResolver{}

				m.On("Resolve", mock.Anything).Return(nil, err)

				sut.Next(m)
				_, err = sut.Resolve(ctx, newRequest("cname.example.", AAAA))

				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring("forward error"))
			})
		})
		When("Ip 4 mapping is defined for custom domain and", func() {
			Context("filterUnmappedTypes is true", func() {
				BeforeEach(func() { cfg.FilterUnmappedTypes = true })
				It("defined ip4 query should be resolved from zone mappings and should use the TTL defined in the zone", func() {
					Expect(sut.Resolve(ctx, newRequest("example.zone.", A))).
						Should(
							SatisfyAll(
								BeDNSRecord("example.zone.", A, "1.2.3.4"),
								HaveTTL(BeNumerically("==", zoneTTL)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
				It("defined ip4 query should be resolved", func() {
					Expect(sut.Resolve(ctx, newRequest("custom.domain.", A))).
						Should(
							SatisfyAll(
								BeDNSRecord("custom.domain.", A, "192.168.143.123"),
								HaveTTL(BeNumerically("==", TTL)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
				It("TXT query for defined mapping should return NOERROR with an SOA in the authority section", func() {
					Expect(sut.Resolve(ctx, newRequest("custom.domain.", TXT))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveSOARecord(TTL, TTL),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
				It("ip6 query should return NOERROR with an SOA in the authority section", func() {
					Expect(sut.Resolve(ctx, newRequest("custom.domain.", AAAA))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveSOARecord(TTL, TTL),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
			})

			Context("filterUnmappedTypes is false", func() {
				BeforeEach(func() { cfg.FilterUnmappedTypes = false })
				It("defined ip4 query should be resolved", func() {
					Expect(sut.Resolve(ctx, newRequest("custom.domain.", A))).
						Should(
							SatisfyAll(
								BeDNSRecord("custom.domain.", A, "192.168.143.123"),
								HaveTTL(BeNumerically("==", TTL)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
				It("TXT query for defined mapping should be delegated to next resolver", func() {
					Expect(sut.Resolve(ctx, newRequest("custom.domain.", TXT))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// delegate was executed
					m.AssertExpectations(GinkgoT())
				})
				It("ip6 query should return NOERROR and empty result", func() {
					Expect(sut.Resolve(ctx, newRequest("custom.domain.", AAAA))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// delegate was executed
					m.AssertExpectations(GinkgoT())
				})
			})
		})
		When("Ip 6 mapping is defined for custom domain ", func() {
			It("ip6 query should be resolved", func() {
				Expect(sut.Resolve(ctx, newRequest("ip6.domain.", AAAA))).
					Should(
						SatisfyAll(
							BeDNSRecord("ip6.domain.", AAAA, "2001:db8:85a3::8a2e:370:7334"),
							HaveTTL(BeNumerically("==", TTL)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				// will not delegate to next resolver
				m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
			})
		})
		When("Multiple IPs are defined for custom domain ", func() {
			It("all IPs for the current type should be returned", func() {
				By("IPv6 query", func() {
					Expect(sut.Resolve(ctx, newRequest("multiple.ips.", AAAA))).
						Should(
							SatisfyAll(
								BeDNSRecord("multiple.ips.", AAAA, "2001:db8:85a3::8a2e:370:7334"),
								HaveTTL(BeNumerically("==", TTL)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})

				By("IPv4 query", func() {
					Expect(sut.Resolve(ctx, newRequest("multiple.ips.", A))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(2),
									ContainElements(
										BeDNSRecord("multiple.ips.", A, "192.168.143.123"),
										BeDNSRecord("multiple.ips.", A, "192.168.143.125"),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
			})
		})
		When("A CNAME record is defined for custom domain ", func() {
			It("preserves target EDNS and request metadata without mutating the alias", func() {
				request := newRequestWithClientID("cname.example.", A, "192.0.2.1", "laptop")
				request.ClientNames = []string{"laptop"}
				request.Protocol = RequestProtocolTCP
				request.RequestTS = time.Now()
				request.AskedAgain = true
				request.Req.CheckingDisabled = true
				request.Req.SetEdns0(1232, true)
				addEcsOption(request.Req, net.ParseIP("192.0.2.0"), 24)
				original := request.Req.Copy()
				m.ResolveFn = func(_ context.Context, target *Request) (*Response, error) {
					Expect(target.ClientNames).Should(Equal(request.ClientNames))
					Expect(target.ClientIP).Should(Equal(request.ClientIP))
					Expect(target.RequestClientID).Should(Equal(request.RequestClientID))
					Expect(target.Protocol).Should(Equal(request.Protocol))
					Expect(target.RequestTS).Should(Equal(request.RequestTS))
					Expect(target.AskedAgain).Should(BeTrue())
					Expect(target.Req.Question[0].Name).Should(Equal("example.com."))
					Expect(target.Req.CheckingDisabled).Should(BeTrue())
					Expect(target.Req.IsEdns0()).ShouldNot(BeNil())
					Expect(target.Req.IsEdns0().Do()).Should(BeTrue())
					Expect(util.GetEdns0Option[*dns.EDNS0_SUBNET](target.Req)).ShouldNot(BeNil())
					target.Req.IsEdns0().SetDo(false)

					return &Response{Res: new(dns.Msg).SetReply(target.Req)}, nil
				}
				_, err := sut.Resolve(ctx, request)
				Expect(err).Should(Succeed())
				Expect(request.Req.Copy()).Should(Equal(original))
			})

			It("should not recurse if the request is strictly a CNAME request", func() {
				By("CNAME query", func() {
					Expect(sut.Resolve(ctx, newRequest("cname.domain", CNAME))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(1),
									ContainElements(
										BeDNSRecord("cname.domain.", CNAME, "custom.domain."),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
			})
			It("all CNAMES for the current type should be recursively resolved when relying on other Mappings", func() {
				By("A query", func() {
					Expect(sut.Resolve(ctx, newRequest("cname.domain", A))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(2),
									ContainElements(
										BeDNSRecord("cname.domain.", CNAME, "custom.domain."),
										BeDNSRecord("custom.domain.", A, "192.168.143.123"),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
				By("AAAA query", func() {
					Expect(sut.Resolve(ctx, newRequest("cname.ip6", AAAA))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(2),
									ContainElements(
										BeDNSRecord("cname.ip6.", CNAME, "ip6.domain."),
										BeDNSRecord("ip6.domain.", AAAA, "2001:db8:85a3::8a2e:370:7334"),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
			})
			It("should return an error when the CNAME is recursive", func() {
				By("CNAME query", func() {
					_, err := sut.Resolve(ctx, newRequest("cname.recursive", A))
					Expect(err).Should(HaveOccurred())
					Expect(err.Error()).Should(ContainSubstring("CNAME loop detected:"))
					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
			})
			It("all CNAMES for the current type should be returned when relying on public DNS", func() {
				By("CNAME query", func() {
					Expect(sut.Resolve(ctx, newRequest("cname.example", A))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									ContainElements(
										BeDNSRecord("cname.example.", CNAME, "example.com."),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will delegate to next resolver
					m.AssertCalled(GinkgoT(), "Resolve", mock.Anything)
				})
			})
			It("should pass the client names on when the target is resolved by the next resolver", func() {
				request := newRequestWithClient("cname.example", A, "192.0.2.55", "laptop")

				Expect(sut.Resolve(ctx, request)).Should(HaveResponseType(ResponseTypeCUSTOMDNS))

				m.AssertCalled(GinkgoT(), "Resolve", mock.MatchedBy(func(req *Request) bool {
					return req.Req.Question[0].Name == "example.com." &&
						slices.Equal(req.ClientNames, []string{"laptop"})
				}))
			})
			It("should not panic when CNAME points to external domain and next resolver returns NoResponse", func() {
				// When CustomDNSResolver is wrapped by RewriterResolver (as it is in server.go),
				// the next resolver is set to NoOpResolver, which returns NoResponse.
				// processCNAME must not access targetResp.Res.Answer
				// when targetResp is NoResponse (where Res is nil).

				// Set next resolver to NoOpResolver to simulate RewriterResolver wrapping
				sut.Next(NewNoOpResolver())

				// This should not panic, even though NoOpResolver returns NoResponse
				resp, err := sut.Resolve(ctx, newRequest("cname.example", A))

				// Should not panic or error
				Expect(err).ShouldNot(HaveOccurred())

				// Should return the CNAME record (but not the target A record since next resolver has no answer)
				Expect(resp).Should(
					SatisfyAll(
						WithTransform(ToAnswer, SatisfyAll(
							ContainElements(
								BeDNSRecord("cname.example.", CNAME, "example.com."),
							),
						)),
						HaveResponseType(ResponseTypeCUSTOMDNS),
						HaveReason("CUSTOM DNS"),
						HaveReturnCode(dns.RcodeSuccess),
					),
				)
			})
		})
		When("Querying other record types", func() {
			It("Returns an SRV response", func() {
				Expect(sut.Resolve(ctx, newRequest("srv", SRV))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, SatisfyAll(
								ContainElements(
									BeDNSRecord("srv.", SRV, "0 5 12345 service"),
								),
							)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("Returns a TXT response", func() {
				Expect(sut.Resolve(ctx, newRequest("txt", TXT))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, SatisfyAll(
								ContainElements(
									BeDNSRecord("txt.", TXT, "space separated value"),
								),
							)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})
		When("An unsupported DNS record type is defined in the config", func() {
			It("returns NODATA for a query of that type", func() {
				By("MX query", func() {
					Expect(sut.Resolve(ctx, newRequest("mx.domain", MX))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, BeEmpty()),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})
			})
		})
		When("HTTPS or SVCB records are defined in the zone", func() {
			It("returns the HTTPS records with their SvcParams and zone TTL", func() {
				resp, err := sut.Resolve(ctx, newRequest("https.zone.", HTTPS))
				Expect(err).Should(Succeed())
				Expect(resp).Should(
					SatisfyAll(
						WithTransform(ToAnswer, SatisfyAll(
							HaveLen(2),
							ContainElements(
								BeDNSRecord("https.zone.", HTTPS, `1 . alpn="h3,h2" ipv4hint="192.168.1.10"`),
								BeDNSRecord("https.zone.", HTTPS, `2 alt.https.zone. alpn="h2" port="8443"`),
							),
						)),
						HaveTTL(BeNumerically("==", 1800)),
						HaveResponseType(ResponseTypeCUSTOMDNS),
						HaveReason("CUSTOM DNS"),
						HaveReturnCode(dns.RcodeSuccess),
					),
				)

				// will not delegate to next resolver
				m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
			})
			It("returns an AliasMode HTTPS record", func() {
				Expect(sut.Resolve(ctx, newRequest("alias.zone.", HTTPS))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, SatisfyAll(
								HaveLen(1),
								ContainElements(BeDNSRecord("alias.zone.", HTTPS, "0 pool.svc.example.")),
							)),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("returns SVCB records for an SVCB query", func() {
				Expect(sut.Resolve(ctx, newRequest("_dns.resolver.zone.", SVCB))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, SatisfyAll(
								HaveLen(1),
								ContainElements(
									BeDNSRecord("_dns.resolver.zone.", SVCB, `1 dns.resolver.zone. alpn="dot" port="853"`),
								),
							)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("does not answer an HTTPS query with an SVCB record, or the other way round", func() {
				By("HTTPS query for a name with SVCB records", func() {
					Expect(sut.Resolve(ctx, newRequest("_dns.resolver.zone.", HTTPS))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, BeEmpty()),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})

				By("SVCB query for a name with HTTPS records", func() {
					Expect(sut.Resolve(ctx, newRequest("https.zone.", SVCB))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, BeEmpty()),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})
			})
			It("keeps answering the address records of the same name", func() {
				Expect(sut.Resolve(ctx, newRequest("https.zone.", A))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, SatisfyAll(
								HaveLen(1),
								ContainElements(BeDNSRecord("https.zone.", A, "192.168.1.10")),
							)),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("answers a subdomain under the queried name without sharing the zone record", func() {
				subdomain, err := sut.Resolve(ctx, newRequest("www.https.zone.", HTTPS))
				Expect(err).Should(Succeed())

				apex, err := sut.Resolve(ctx, newRequest("https.zone.", HTTPS))
				Expect(err).Should(Succeed())

				// each response gets its own records: answering the second query must not
				// rename the records of the first one
				Expect(subdomain).Should(
					WithTransform(ToAnswer, SatisfyAll(
						HaveLen(2),
						ContainElements(
							BeDNSRecord("www.https.zone.", HTTPS, `1 . alpn="h3,h2" ipv4hint="192.168.1.10"`),
							BeDNSRecord("www.https.zone.", HTTPS, `2 alt.https.zone. alpn="h2" port="8443"`),
						),
					)),
				)
				Expect(apex).Should(
					WithTransform(ToAnswer, SatisfyAll(
						HaveLen(2),
						HaveEach(WithTransform(func(rr dns.RR) string { return rr.Header().Name }, Equal("https.zone."))),
					)),
				)
			})
		})
		When("A zone entry has a record type custom DNS cannot answer from", func() {
			It("answers the query type that is defined for the name", func() {
				Expect(sut.Resolve(ctx, newRequest("unsupported.mixed.", A))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, SatisfyAll(
								HaveLen(1),
								ContainElements(BeDNSRecord("unsupported.mixed.", A, "5.6.7.8")),
							)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("answers the zone apex although the zone carries SOA and NS records", func() {
				Expect(sut.Resolve(ctx, newRequest("apex.zone.", A))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, SatisfyAll(
								HaveLen(1),
								ContainElements(BeDNSRecord("apex.zone.", A, "9.9.9.9")),
							)),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("returns NODATA for an unmapped query type instead of an error", func() {
				Expect(sut.Resolve(ctx, newRequest("ns.zone.", TXT))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, BeEmpty()),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("returns NODATA when that unsupported type itself is requested", func() {
				Expect(sut.Resolve(ctx, newRequest("unsupported.mixed.", dns.Type(dns.TypeCAA)))).
					Should(
						SatisfyAll(
							WithTransform(ToAnswer, BeEmpty()),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})
		When("Reverse DNS request is received", func() {
			It("should resolve the defined domain name", func() {
				By("ipv4", func() {
					Expect(sut.Resolve(ctx, newRequest("123.143.168.192.in-addr.arpa.", PTR))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(2),
									ContainElements(
										BeDNSRecord("123.143.168.192.in-addr.arpa.", PTR, "custom.domain."),
										BeDNSRecord("123.143.168.192.in-addr.arpa.", PTR, "multiple.ips."),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})

				By("ipv6", func() {
					Expect(sut.Resolve(ctx, newRequest("4.3.3.7.0.7.3.0.e.2.a.8.0.0.0.0.0.0.0.0.3.a.5.8.8.b.d.0.1.0.0.2.ip6.arpa.",
						PTR))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(2),
									ContainElements(
										BeDNSRecord("4.3.3.7.0.7.3.0.e.2.a.8.0.0.0.0.0.0.0.0.3.a.5.8.8.b.d.0.1.0.0.2.ip6.arpa.",
											PTR, "ip6.domain."),
										BeDNSRecord("4.3.3.7.0.7.3.0.e.2.a.8.0.0.0.0.0.0.0.0.3.a.5.8.8.b.d.0.1.0.0.2.ip6.arpa.",
											PTR, "multiple.ips."),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
			})
		})
		When("Reverse DNS request uses a different case", func() {
			It("should resolve the defined domain name", func() {
				By("ipv4", func() {
					Expect(sut.Resolve(ctx, newRequest("123.143.168.192.IN-ADDR.ARPA.", PTR))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(2),
									ContainElements(
										BeDNSRecord("123.143.168.192.IN-ADDR.ARPA.", PTR, "custom.domain."),
										BeDNSRecord("123.143.168.192.IN-ADDR.ARPA.", PTR, "multiple.ips."),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})

				By("ipv6", func() {
					Expect(sut.Resolve(ctx, newRequest("4.3.3.7.0.7.3.0.E.2.A.8.0.0.0.0.0.0.0.0.3.A.5.8.8.B.D.0.1.0.0.2.IP6.ARPA.",
						PTR))).
						Should(
							SatisfyAll(
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(2),
									ContainElements(
										BeDNSRecord("4.3.3.7.0.7.3.0.E.2.A.8.0.0.0.0.0.0.0.0.3.A.5.8.8.B.D.0.1.0.0.2.IP6.ARPA.",
											PTR, "ip6.domain."),
										BeDNSRecord("4.3.3.7.0.7.3.0.E.2.A.8.0.0.0.0.0.0.0.0.3.A.5.8.8.B.D.0.1.0.0.2.IP6.ARPA.",
											PTR, "multiple.ips."),
									),
								)),
								HaveResponseType(ResponseTypeCUSTOMDNS),
								HaveReason("CUSTOM DNS"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// will not delegate to next resolver
					m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
				})
			})
		})
		When("Domain mapping is defined", func() {
			It("subdomain must also match", func() {
				Expect(sut.Resolve(ctx, newRequest("ABC.CUSTOM.DOMAIN.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("ABC.CUSTOM.DOMAIN.", A, "192.168.143.123"),
							HaveTTL(BeNumerically("==", TTL)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				// will not delegate to next resolver
				m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
			})
		})
	})

	Describe("LookupReverse", func() {
		It("returns the mapped domain names for a known IPv4 address", func() {
			Expect(sut.LookupReverse(net.ParseIP("192.168.143.123"))).
				Should(ConsistOf("custom.domain", "multiple.ips"))
		})

		It("returns the mapped domain names for a known IPv6 address", func() {
			Expect(sut.LookupReverse(net.ParseIP("2001:0db8:85a3:0000:0000:8a2e:0370:7334"))).
				Should(ConsistOf("ip6.domain", "multiple.ips"))
		})

		It("returns nil for an unknown IP", func() {
			Expect(sut.LookupReverse(net.ParseIP("8.8.8.8"))).Should(BeNil())
		})
	})

	Describe("Delegating to next resolver", func() {
		When("no mapping for domain exist", func() {
			It("should delegate to next resolver", func() {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// delegate was executed
				m.AssertExpectations(GinkgoT())
			})
		})
	})

	Describe("Domain rewriting", func() {
		BeforeEach(func() {
			cfg.Rewrite = map[string]string{
				"source.test": "custom.domain",
				"ip6.test":    "ip6.domain",
			}
			// Recreate resolver with rewrite configuration
			sut = NewCustomDNSResolver(cfg)
			m = &mockResolver{}
			m.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
			sut.Next(m)
		})

		When("the mapping has no answer of the requested type and fallbackUpstream is set", func() {
			BeforeEach(func() {
				cfg.FallbackUpstream = true
			})

			It("should ask the next resolver with the original name", func() {
				var seen *string

				m, seen = newRecordingResolver(AAAA, "2001:db8::1")
				sut.Next(m)

				// custom.domain has an A record only, so the AAAA query ends up
				// as an empty CUSTOM DNS answer
				Expect(sut.Resolve(ctx, newRequest("www.source.test.", AAAA))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				Expect(*seen).Should(Equal("www.source.test."))
			})
		})

		When("the rewritten domain is not in the mapping", func() {
			BeforeEach(func() {
				cfg.Rewrite["nomatch.test"] = "nomatch.example"
			})

			It("should ask the next resolver with the original name", func() {
				var seen *string

				m, seen = newRecordingResolver(A, "192.192.192.192")
				sut.Next(m)

				Expect(sut.Resolve(ctx, newRequest("www.nomatch.test.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.nomatch.test.", A, "192.192.192.192"),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				Expect(*seen).Should(Equal("www.nomatch.test."))
				Expect(m.Calls).Should(HaveLen(1))
			})
		})

		When("the mapping has no answer of the requested type and filterUnmappedTypes is false", func() {
			BeforeEach(func() {
				cfg.FilterUnmappedTypes = false
			})

			It("should ask the next resolver with the original name", func() {
				var seen *string

				m, seen = newRecordingResolver(AAAA, "2001:db8::1")
				sut.Next(m)

				// custom.domain has an A record only, so the AAAA query is unmapped
				Expect(sut.Resolve(ctx, newRequest("www.source.test.", AAAA))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				Expect(*seen).Should(Equal("www.source.test."))
				Expect(m.Calls).Should(HaveLen(1))
			})
		})

		When("the mapping itself fails and fallbackUpstream is set", func() {
			BeforeEach(func() {
				cfg.FallbackUpstream = true
				cfg.Rewrite["loop.test"] = "cname.recursive"
			})

			It("should ask the next resolver with the original name", func() {
				var seen *string

				m, seen = newRecordingResolver(A, "192.192.192.192")
				sut.Next(m)

				// the rewrite target is a self-referential CNAME: processRequest errors
				Expect(sut.Resolve(ctx, newRequest("www.loop.test.", A))).
					Should(HaveResponseType(ResponseTypeRESOLVED))

				Expect(*seen).Should(Equal("www.loop.test."))
			})
		})

		When("request matches rewrite rule", func() {
			It("should rewrite subdomain and resolve from mapping", func() {
				// Request for www.source.test should be rewritten to www.custom.domain
				// and resolved from the mapping (custom.domain matches)
				Expect(sut.Resolve(ctx, newRequest("www.source.test.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.source.test.", A, "192.168.143.123"),
							HaveTTL(BeNumerically("==", TTL)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// will not delegate to next resolver
				m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
			})

			It("should rewrite nested subdomain and resolve from mapping", func() {
				// Nested subdomain should also be rewritten
				Expect(sut.Resolve(ctx, newRequest("api.www.source.test.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("api.www.source.test.", A, "192.168.143.123"),
							HaveTTL(BeNumerically("==", TTL)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// will not delegate to next resolver
				m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
			})

			It("should rewrite to IPv6 mapping", func() {
				Expect(sut.Resolve(ctx, newRequest("www.ip6.test.", AAAA))).
					Should(
						SatisfyAll(
							BeDNSRecord("www.ip6.test.", AAAA, "2001:db8:85a3::8a2e:370:7334"),
							HaveTTL(BeNumerically("==", TTL)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// will not delegate to next resolver
				m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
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

		When("request does not match rewrite rule", func() {
			It("should not rewrite and handle normally", func() {
				Expect(sut.Resolve(ctx, newRequest("custom.domain.", A))).
					Should(
						SatisfyAll(
							BeDNSRecord("custom.domain.", A, "192.168.143.123"),
							HaveTTL(BeNumerically("==", TTL)),
							HaveResponseType(ResponseTypeCUSTOMDNS),
							HaveReason("CUSTOM DNS"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// will not delegate to next resolver
				m.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
			})
		})
	})
})
