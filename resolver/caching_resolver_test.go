package resolver

import (
	"context"
	"crypto"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/creasty/defaults"
	"github.com/mia0x75/brolly/cache"
	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/evt"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/log"
	. "github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
)

func TestCachingResolverPositiveAnswersWithAuthoritySOA(t *testing.T) {
	for _, qtype := range []uint16{dns.TypeA, dns.TypeCNAME, dns.TypeANY} {
		t.Run(dns.TypeToString[qtype], func(t *testing.T) {
			g := NewWithT(t)
			cfg := config.Caching{CacheTimeNegative: config.Duration(time.Minute)}
			resolver := &CachingResolver{configurable: withConfig(&cfg)}
			msg := new(dns.Msg).SetQuestion("host.example.", qtype)
			msg.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300}, A: net.IPv4(192, 0, 2, 1)}}
			if qtype == dns.TypeCNAME {
				msg.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 300}, Target: "alias.example."}}
			}
			msg.Ns = []dns.RR{&dns.SOA{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60}, Minttl: 5}}
			g.Expect(resolver.prepareCacheTTLs(msg)).To(Equal(300 * time.Second))
			g.Expect(msg.Ns[0].Header().Ttl).To(Equal(uint32(60)))
		})
	}
}

func TestCachingResolverDoesNotInsertZeroNegativeTTL(t *testing.T) {
	for _, zero := range []string{"SOA TTL", "SOA MINIMUM"} {
		t.Run(zero, func(t *testing.T) {
			g := NewWithT(t)
			cfg := config.Caching{CacheTimeNegative: config.Duration(30 * time.Minute)}
			resolver := &CachingResolver{configurable: withConfig(&cfg), typed: withType("caching"), resultCache: cache.NewCache[cachedAnswer](cache.Options{})}
			calls := 0
			upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
				calls++
				msg := new(dns.Msg).SetReply(req.Req)
				msg.Rcode = dns.RcodeNameError
				soa := &dns.SOA{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60}, Ns: "ns.example.", Mbox: "hostmaster.example.", Minttl: 60}
				if zero == "SOA TTL" {
					soa.Hdr.Ttl = 0
				} else {
					soa.Minttl = 0
				}
				msg.Ns = []dns.RR{soa}

				return &Response{Res: msg, RType: ResponseTypeRESOLVED}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			chain := Chain(resolver, upstream)
			for range 2 {
				response, err := chain.Resolve(t.Context(), newRequest("host.example.", A))
				g.Expect(err).To(Succeed())
				g.Expect(response.RType).To(Equal(ResponseTypeRESOLVED))
			}
			g.Expect(calls).To(Equal(2))
			g.Expect(resolver.EntryCount()).To(BeZero())
			storage := NewMockExpiringCache[cachedAnswer](t)
			storage.On("GetContext", mock.Anything, mock.Anything).Return((*cachedAnswer)(nil), time.Duration(0)).Once()
			storage.On("Put", mock.Anything, mock.Anything, mock.Anything).Maybe()
			resolver.resultCache = storage
			_, err := chain.Resolve(t.Context(), newRequest("host.example.", A))
			g.Expect(err).To(Succeed())
			storage.AssertNotCalled(t, "Put", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestCachingResolverNegativeMaxTime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rcode   int
		withSOA bool
	}{
		{"NXDOMAIN", dns.RcodeNameError, true},
		{"NODATA", dns.RcodeSuccess, true},
		{"NXDOMAIN without SOA", dns.RcodeNameError, false},
		{"NODATA without SOA", dns.RcodeSuccess, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := NewWithT(t)
				cfg := config.Caching{MaxCachingTime: config.Duration(time.Second), CacheTimeNegative: config.Duration(time.Hour)}
				resolver := &CachingResolver{configurable: withConfig(&cfg), typed: withType("caching"), resultCache: cache.NewCache[cachedAnswer](cache.Options{})}
				calls := 0
				upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
					calls++
					msg := new(dns.Msg).SetReply(req.Req)
					msg.Rcode = tc.rcode
					if tc.withSOA {
						msg.Ns = []dns.RR{&dns.SOA{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 3600}, Ns: "ns.example.", Mbox: "hostmaster.example.", Minttl: 3600}}
					}

					return &Response{Res: msg, RType: ResponseTypeRESOLVED}, nil
				}}
				upstream.On("Resolve", mock.Anything).Return(nil, nil)
				chain := Chain(resolver, upstream)
				first, err := chain.Resolve(t.Context(), newRequest("host.example.", A))
				g.Expect(err).To(Succeed())
				if tc.withSOA && first.Res.Ns[0].Header().Ttl != 1 {
					t.Errorf("SOA TTL = %d, want 1", first.Res.Ns[0].Header().Ttl)
				}
				hit, err := chain.Resolve(t.Context(), newRequest("host.example.", A))
				g.Expect(err).To(Succeed())
				g.Expect(hit.RType).To(Equal(ResponseTypeCACHED))
				time.Sleep(2 * time.Second)
				response, err := chain.Resolve(t.Context(), newRequest("host.example.", A))
				g.Expect(err).To(Succeed())
				g.Expect(response.RType).To(Equal(ResponseTypeRESOLVED))
				g.Expect(calls).To(Equal(2))
			})
		})
	}
}

func TestCachingResolverNegativeTTLBounds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rcode    int
		soaTTL   uint32
		minimum  uint32
		cnameTTL uint32
		maxTime  time.Duration
		want     time.Duration
	}{
		{"NXDOMAIN SOA TTL", dns.RcodeNameError, 8, 20, 0, 0, 8 * time.Second},
		{"NODATA SOA minimum", dns.RcodeSuccess, 20, 8, 0, 0, 8 * time.Second},
		{"NXDOMAIN CNAME", dns.RcodeNameError, 20, 10, 4, 0, 4 * time.Second},
		{"NODATA CNAME and SOA", dns.RcodeSuccess, 20, 8, 30, 0, 8 * time.Second},
		{"configured upper bound", dns.RcodeNameError, 3600, 3600, 0, 0, 30 * time.Minute},
		{"no SOA compatibility", dns.RcodeNameError, 0, 0, 0, 0, 30 * time.Minute},
		{"NXDOMAIN maxTime aging", dns.RcodeNameError, 3600, 3600, 0, 4 * time.Second, 4 * time.Second},
		{"NODATA maxTime aging", dns.RcodeSuccess, 3600, 3600, 0, 4 * time.Second, 4 * time.Second},
		{"CNAME below maxTime", dns.RcodeNameError, 20, 10, 4, time.Minute, 4 * time.Second},
		{"SOA minimum below maxTime", dns.RcodeSuccess, 20, 8, 0, time.Minute, 8 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := NewWithT(t)
				cfg := config.Caching{CacheTimeNegative: config.Duration(30 * time.Minute), MinCachingTime: config.Duration(time.Hour)}
				cfg.MaxCachingTime = config.Duration(tc.maxTime)
				resolver := &CachingResolver{configurable: withConfig(&cfg), typed: withType("caching"), resultCache: cache.NewCache[cachedAnswer](cache.Options{})}
				calls := 0
				upstream := NewMockChainedResolver(t)
				upstream.EXPECT().GetNext().Return(nil)
				upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *Request) (*Response, error) {
					calls++
					msg := new(dns.Msg).SetReply(req.Req)
					msg.Rcode = tc.rcode
					if tc.soaTTL != 0 {
						msg.Ns = []dns.RR{&dns.SOA{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: tc.soaTTL}, Ns: "ns.example.", Mbox: "hostmaster.example.", Minttl: tc.minimum}}
					}
					if tc.cnameTTL != 0 {
						msg.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: tc.cnameTTL}, Target: "gone.example."}}
					}

					return &Response{Res: msg, RType: ResponseTypeRESOLVED}, nil
				})
				chain := Chain(resolver, upstream)
				first, err := chain.Resolve(t.Context(), newRequest("host.example.", A))
				g.Expect(err).To(Succeed())
				soaTTL := min(tc.soaTTL, tc.minimum)
				if tc.maxTime > 0 {
					soaTTL = min(soaTTL, uint32(tc.maxTime/time.Second))
				}
				if tc.soaTTL != 0 {
					g.Expect(first.Res.Ns[0].Header().Ttl).To(Equal(soaTTL))
				}
				time.Sleep(2 * time.Second)
				hit, err := chain.Resolve(t.Context(), newRequest("host.example.", A))
				g.Expect(err).To(Succeed())
				g.Expect(hit.RType).To(Equal(ResponseTypeCACHED))
				if tc.soaTTL != 0 {
					g.Expect(hit.Res.Ns[0].Header().Ttl).To(Equal(soaTTL - 2))
				}
				if tc.cnameTTL != 0 {
					g.Expect(hit.Res.Answer[0].Header().Ttl).To(Equal(tc.cnameTTL - 2))
				}
				time.Sleep(tc.want - time.Second)
				response, err := chain.Resolve(t.Context(), newRequest("host.example.", A))
				g.Expect(err).To(Succeed())
				g.Expect(response.RType).To(Equal(ResponseTypeRESOLVED))
				g.Expect(calls).To(Equal(2))
			})
		})
	}
}

func TestCachingResolverSeparatesDNSSECAndClasses(t *testing.T) {
	for _, kind := range []string{"dnssec", "class"} {
		t.Run(kind, func(t *testing.T) {
			g := NewWithT(t)
			caching, err := NewCachingResolver(t.Context(), config.Caching{CacheTimeNegative: config.Duration(time.Minute)}, config.DNSSEC{})
			g.Expect(err).Should(Succeed())
			upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
				msg := new(dns.Msg).SetReply(req.Req)
				if req.Req.Question[0].Qclass == dns.ClassINET {
					msg.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300}, A: net.IPv4(192, 0, 2, 10)}}
				}
				if opt := req.Req.IsEdns0(); opt != nil && opt.Do() {
					msg.Answer = append(msg.Answer, &dns.RRSIG{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300}, TypeCovered: dns.TypeA})
				}

				return &Response{Res: msg, RType: ResponseTypeRESOLVED}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			chain := Chain(caching, upstream)
			first := newRequest("host.example.", A)
			if kind == "class" {
				first.Req.Question[0].Qclass = dns.ClassCHAOS
			}
			_, err = chain.Resolve(t.Context(), first)
			g.Expect(err).Should(Succeed())
			second := newRequest("host.example.", A)
			want := 1
			if kind == "dnssec" {
				second.Req.SetEdns0(1232, true)
				want = 2
			}
			response, err := chain.Resolve(t.Context(), second)
			g.Expect(err).Should(Succeed())
			g.Expect(response.Res.Answer).Should(HaveLen(want))
			g.Expect(response.RType).Should(Equal(ResponseTypeRESOLVED))
		})
	}
}

func TestCachingExclusionsRejectSingleSlash(t *testing.T) {
	g := NewWithT(t)
	resolver := &CachingResolver{}
	g.Expect(configureExclusions(resolver, &config.Caching{Exclude: []string{"/"}})).Should(HaveOccurred())
	g.Expect(configureExclusions(resolver, &config.Caching{Exclude: []string{"//", "/example/"}})).Should(Succeed())
	g.Expect(configureExclusions(resolver, &config.Caching{Exclude: []string{"/[/"}})).Should(HaveOccurred())
}

func TestCachingResolverEvictsExpiredAnswers(t *testing.T) {
	g := NewWithT(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	resolver, err := NewCachingResolver(ctx, config.Caching{Prefetching: false}, config.DNSSEC{})
	g.Expect(err).Should(Succeed())

	answer := func() weak.Pointer[byte] {
		value := make([]byte, 64*1024)
		pointer := weak.Make(&value[0])
		resolver.resultCache.Put("expired", &cachedAnswer{wire: value}, time.Millisecond)

		return pointer
	}()

	// A cache miss or a zero live count does not prove expired storage was freed.
	g.Eventually(func() bool {
		runtime.GC()

		return answer.Value() == nil
	}, 10*time.Second, 20*time.Millisecond).Should(BeTrue())
	runtime.KeepAlive(resolver)
}

func TestCachingResolverDNS64WithDNSSEC(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	const zone = "example."
	key := &dns.DNSKEY{
		Hdr:   dns.RR_Header{Name: zone, Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET, Ttl: 300},
		Flags: 257, Protocol: 3, Algorithm: dns.ECDSAP256SHA256,
	}
	private, err := key.Generate(256)
	g.Expect(err).Should(Succeed())
	for key.KeyTag() == 0 {
		private, err = key.Generate(256)
		g.Expect(err).Should(Succeed())
	}
	address := &dns.A{Hdr: dns.RR_Header{Name: "ipv4only.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300}, A: net.IPv4(192, 0, 2, 1)}
	signature := &dns.RRSIG{
		Hdr:       dns.RR_Header{Name: address.Hdr.Name, Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300},
		Algorithm: key.Algorithm, KeyTag: key.KeyTag(), SignerName: zone,
		Inception: uint32(time.Now().Add(-time.Hour).Unix()), Expiration: uint32(time.Now().Add(time.Hour).Unix()),
	}
	g.Expect(signature.Sign(private.(crypto.Signer), []dns.RR{address})).Should(Succeed())
	queries := 0
	upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
		queries++
		msg := new(dns.Msg)
		msg.SetReply(req.Req)
		if req.Req.Question[0].Qtype == dns.TypeA {
			msg.Answer = []dns.RR{dns.Copy(address), dns.Copy(signature)}
		}

		return &Response{Res: msg, RType: ResponseTypeRESOLVED}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	dnssecCfg, err := config.WithDefaults[config.DNSSEC]()
	g.Expect(err).Should(Succeed())
	dnssecCfg.Validate = true
	dnssecCfg.TrustAnchors = []string{key.String()}
	validator, err := NewDNSSECResolver(ctx, dnssecCfg, upstream)
	g.Expect(err).Should(Succeed())
	cacheCfg, err := config.WithDefaults[config.Caching]()
	g.Expect(err).Should(Succeed())
	caching, err := NewCachingResolver(ctx, cacheCfg, dnssecCfg)
	g.Expect(err).Should(Succeed())
	chain := Chain(validator, caching, NewDNS64Resolver(config.DNS64{
		Enable: true, Prefixes: []netip.Prefix{netip.MustParsePrefix("64:ff9b::/96")},
	}), upstream)
	for range 2 {
		response, resolveErr := chain.Resolve(ctx, newRequest(address.Hdr.Name, AAAA))
		g.Expect(resolveErr).Should(Succeed())
		g.Expect(response).Should(SatisfyAll(HaveReturnCode(dns.RcodeSuccess), HaveResponseType(ResponseTypeSYNTHESIZED),
			BeDNSRecord(address.Hdr.Name, AAAA, "64:ff9b::c000:201")))
		g.Expect(response.Res.AuthenticatedData).Should(BeFalse())
	}
	g.Expect(queries).Should(Equal(4))
	g.Expect(caching.EntryCount()).Should(BeZero())
}

var _ = Describe("CachingResolver", func() {
	var (
		sut        *CachingResolver
		sutConfig  config.Caching
		m          *mockResolver
		mockAnswer *dns.Msg
		ctx        context.Context
		cancelFn   context.CancelFunc
		cacheMock  *MockExpiringCache[cachedAnswer]
	)

	Describe("Type", func() {
		It("follows conventions", func() {
			expectValidResolverType(sut)
		})
	})

	BeforeEach(func() {
		sutConfig = config.Caching{}
		if err := defaults.Set(&sutConfig); err != nil {
			panic(err)
		}
		mockAnswer = new(dns.Msg)
	})

	JustBeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)

		sut, _ = NewCachingResolver(ctx, sutConfig, config.DNSSEC{})
		m = &mockResolver{}
		cacheMock = NewMockExpiringCache[cachedAnswer](GinkgoT())
		m.On("Resolve", mock.Anything).Return(&Response{Res: mockAnswer}, nil)
		sut.Next(m)
	})

	Describe("IsEnabled", func() {
		It("is true", func() {
			Expect(sut.IsEnabled()).Should(BeTrue())
		})

		When("max caching time is negative", func() {
			BeforeEach(func() {
				sutConfig = config.Caching{
					MaxCachingTime: config.Duration(time.Minute * -1),
				}
			})
			It("is false", func() {
				Expect(sut.IsEnabled()).Should(BeFalse())
			})
		})
	})

	Describe("LogConfig", func() {
		It("should log something", func() {
			logger, hook := log.NewMockLogger()

			sut.LogConfig(logger)

			Expect(hook.Records()).ShouldNot(BeEmpty())
		})
	})

	Describe("Caching responses", func() {
		When("the authority section contains a signature", func() {
			var sig *dns.RRSIG
			BeforeEach(func() {
				sutConfig.MinCachingTime = config.Duration(time.Hour)
				sutConfig.CacheTimeNegative = config.Duration(time.Minute)
				mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 12, A, "192.0.2.1")
				sig = &dns.RRSIG{
					Hdr:        dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 90},
					OrigTtl:    10,
					Expiration: ^uint32(0),
					SignerName: "example.com.",
				}
				mockAnswer.Ns = []dns.RR{sig}
			})

			It("preserves short answer TTLs and prepares private copies on misses and prefetch", func() {
				res, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(Succeed())
				Expect(res.Res.Answer[0].Header().Ttl).To(Equal(uint32(12)))
				Expect(res.Res.Ns[0].Header().Ttl).To(Equal(uint32(10)))
				Expect(sig.Hdr.Ttl).To(Equal(uint32(90)))

				packed, ttl := sut.reloadCacheEntry(ctx, util.GenerateCacheKey(A, "example.com"))
				Expect(ttl).To(Equal(10 * time.Second))
				Expect(packed).NotTo(BeNil())
				var refreshed dns.Msg
				Expect(refreshed.Unpack(packed.wire)).To(Succeed())
				Expect(refreshed.Answer[0].Header().Ttl).To(Equal(uint32(12)))
				Expect(refreshed.Ns[0].Header().Ttl).To(Equal(uint32(10)))
				Expect(sig.Hdr.Ttl).To(Equal(uint32(90)))
			})

			DescribeTable("ages a negative entry from the proof-limited insertion TTL", func(rcode int) {
				mockAnswer.Rcode = rcode
				mockAnswer.Answer = nil
				sut.resultCache = cacheMock
				cacheMock.On("GetContext", mock.Anything, mock.Anything).Return((*cachedAnswer)(nil), time.Duration(0)).Once()
				var packed *cachedAnswer
				cacheMock.On("Put", mock.Anything, mock.Anything, 10*time.Second).Run(func(args mock.Arguments) {
					packed = args.Get(1).(*cachedAnswer)
				}).Once()
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).To(HaveResponseType(ResponseTypeRESOLVED))
				cacheMock.On("GetContext", mock.Anything, mock.Anything).Return(packed, 4*time.Second).Once()
				hit, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).To(Succeed())
				Expect(hit.RType).To(Equal(ResponseTypeCACHED))
				aged := hit.Res.Ns[0].(*dns.RRSIG)
				Expect(aged.Hdr.Ttl).To(Equal(uint32(4)))
				Expect(aged.OrigTtl).To(Equal(uint32(10)))
			}, Entry("NXDOMAIN", dns.RcodeNameError), Entry("NODATA", dns.RcodeSuccess))

			It("does not store or prefetch an entry with an expired proof", func() {
				sig.Expiration = 1
				sut.resultCache = cacheMock
				cacheMock.On("GetContext", mock.Anything, mock.Anything).Return((*cachedAnswer)(nil), time.Duration(0)).Once()
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).To(HaveResponseType(ResponseTypeRESOLVED))
				packed, ttl := sut.reloadCacheEntry(ctx, util.GenerateCacheKey(A, "example.com"))
				Expect(packed).To(BeNil())
				Expect(ttl).To(BeZero())
			})

			DescribeTable("stores a negative entry no longer than the negative caching time", func(rcode int) {
				mockAnswer.Rcode = rcode
				mockAnswer.Answer = nil
				sig.Hdr.Ttl, sig.OrigTtl = 3600, 3600
				sut.resultCache = cacheMock
				cacheMock.On("GetContext", mock.Anything, mock.Anything).Return((*cachedAnswer)(nil), time.Duration(0)).Once()
				cacheMock.On("Put", mock.Anything, mock.Anything, time.Minute).Once()
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).To(HaveResponseType(ResponseTypeRESOLVED))
			}, Entry("NXDOMAIN", dns.RcodeNameError), Entry("NODATA", dns.RcodeSuccess))
		})

		When("the answer section contains a signature", func() {
			var sig *dns.RRSIG
			BeforeEach(func() {
				sutConfig.MaxCachingTime = config.Duration(time.Minute)
				mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 300, A, "192.0.2.1")
				sig = &dns.RRSIG{
					Hdr:         dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300},
					TypeCovered: dns.TypeA, OrigTtl: 300, Expiration: ^uint32(0), SignerName: "example.com.",
				}
				mockAnswer.Answer = append(mockAnswer.Answer, sig)
			})
			JustBeforeEach(func() {
				sut.resultCache = cacheMock
				cacheMock.On("GetContext", mock.Anything, mock.Anything).Return((*cachedAnswer)(nil), time.Duration(0)).Once()
			})

			It("stores the entry no longer than the maximum caching time", func() {
				cacheMock.On("Put", mock.Anything, mock.Anything, time.Minute).Once()
				res, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(Succeed())
				Expect(res.Res.Answer[0].Header().Ttl).To(Equal(uint32(60)))
			})

			It("stores the entry no longer than the original TTL of the signature", func() {
				sig.OrigTtl = 20
				cacheMock.On("Put", mock.Anything, mock.Anything, 20*time.Second).Once()
				res, err := sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(Succeed())
				Expect(res.Res.Answer[1].Header().Ttl).To(Equal(uint32(20)))
			})

			It("does not store an entry whose signature has expired", func() {
				sig.Expiration = 1
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).To(HaveResponseType(ResponseTypeRESOLVED))
			})
		})

		When("caching with default values is enabled", func() {
			BeforeEach(func() {
				rr1, err := dns.NewRR(fmt.Sprintf("%s\t%d\tIN\t%s\t%s", "example.com.", 600, A, "1.2.3.4"))
				Expect(err).Should(Succeed())

				rr2, err := dns.NewRR(fmt.Sprintf("%s\t%d\tIN\t%s\t%s", "example.com.", 950, CNAME, "cname.example.com"))
				Expect(err).Should(Succeed())

				msg := new(dns.Msg)
				msg.Answer = []dns.RR{rr1, rr2}
				mockAnswer = msg
			})
			It("should cache response and use response's TTL for multiple records", func() {
				By("first request", func() {
					result, err := sut.Resolve(ctx, newRequest("example.com.", A))
					Expect(err).Should(Succeed())
					Expect(result).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
								WithTransform(ToAnswer, SatisfyAll(
									HaveLen(2),
								)),
							),
						)

					Expect(result.Res.Answer[0]).Should(HaveTTL(BeNumerically("==", 600)))
					Expect(result.Res.Answer[1]).Should(HaveTTL(BeNumerically("==", 950)))

					Expect(m.Calls).Should(HaveLen(1))
				})

				By("second request", func() {
					Eventually(func(g Gomega) {
						result, err := sut.Resolve(ctx, newRequest("example.com.", A))
						g.Expect(err).Should(Succeed())
						g.Expect(result).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeCACHED),
									HaveReturnCode(dns.RcodeSuccess),
									WithTransform(ToAnswer, SatisfyAll(
										HaveLen(2),
									)),
								),
							)

						g.Expect(result.Res.Answer[0]).Should(HaveTTL(BeNumerically("<=", 599)))
						g.Expect(result.Res.Answer[1]).Should(HaveTTL(BeNumerically("<=", 949)))

						// still one call to upstream
						g.Expect(m.Calls).Should(HaveLen(1))
					}, "1s").Should(Succeed())
				})
			})
		})
		When("prefetching is enabled", func() {
			BeforeEach(func() {
				sutConfig = config.Caching{
					Prefetching:       true,
					PrefetchExpires:   config.Duration(time.Minute * 120),
					PrefetchThreshold: 0,
					MaxCachingTime:    config.Duration(time.Second),
				}
				mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 1, A, "123.122.121.120")
			})

			It("refreshes a live hot domain", func() {
				m.ResolveFn = func(_ context.Context, _ *Request) (*Response, error) {
					return &Response{Res: mockAnswer, RType: ResponseTypeRESOLVED}, nil
				}

				domainPrefetched := make(chan bool, 1)
				prefetchHitDomain := make(chan bool, 1)
				Expect(Bus().SubscribeOnce(CachingDomainPrefetched, func(domain string) {
					domainPrefetched <- true
				})).Should(Succeed())
				Expect(Bus().SubscribeOnce(CachingPrefetchCacheHit, func(domain string) {
					prefetchHitDomain <- true
				})).Should(Succeed())

				By("priming the cache", func() {
					Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
						Should(HaveResponseType(ResponseTypeRESOLVED))
					Expect(m.Calls).Should(HaveLen(1))
				})

				By("serving the cached answer while refreshing it before expiry", func() {
					Eventually(func() bool {
						response, resolveErr := sut.Resolve(ctx, newRequest("example.com.", A))
						Expect(resolveErr).NotTo(HaveOccurred())
						Expect(response).To(HaveResponseType(ResponseTypeCACHED))

						return len(domainPrefetched) > 0
					}, "2s", "10ms").Should(BeTrue())
					Eventually(domainPrefetched, "6s").Should(Receive(Equal(true)))
					// the reload performed a second upstream query
					Expect(m.Calls).Should(HaveLen(2))
				})

				By("reporting the prefetch hit", func() {
					// The reloaded entry is then served from cache.
					Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
						Should(HaveResponseType(ResponseTypeCACHED))
					Eventually(prefetchHitDomain, "6s").Should(Receive(Equal(true)))
				})
			})
		})
		When("min caching time is defined", func() {
			BeforeEach(func() {
				sutConfig = config.Caching{
					MinCachingTime: config.Duration(time.Minute * 5),
				}
			})
			Context("response TTL is bigger than defined min caching time", func() {
				BeforeEach(func() {
					mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 600, A, "123.122.121.120")
				})

				It("should cache response and use response's TTL", func() {
					By("first request", func() {
						totalCacheCount := make(chan int, 1)
						_ = Bus().SubscribeOnce(CachingResultCacheChanged, func(d int) {
							totalCacheCount <- d
						})
						Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeRESOLVED),
									HaveReturnCode(dns.RcodeSuccess),
									BeDNSRecord("example.com.", A, "123.122.121.120"),
									HaveTTL(BeNumerically("==", 600)),
								),
							)

						Expect(m.Calls).Should(HaveLen(1))

						Expect(totalCacheCount).Should(Receive(Equal(1)))
					})

					By("second request", func() {
						Eventually(func(g Gomega) {
							g.Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
								Should(
									SatisfyAll(
										HaveResponseType(ResponseTypeCACHED),
										HaveReturnCode(dns.RcodeSuccess),
										BeDNSRecord("example.com.", A, "123.122.121.120"),
										// ttl is smaller
										HaveTTL(BeNumerically("<=", 599)),
									),
								)

							// still one call to upstream
							g.Expect(m.Calls).Should(HaveLen(1))
						}, "1s").Should(Succeed())
					})
				})
			})
			Context("response TTL is smaller than defined min caching time", func() {
				Context("A query", func() {
					BeforeEach(func() {
						mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 123, A, "123.122.121.120")
					})

					It("should cache response and use min caching time as TTL", func() {
						By("first request", func() {
							Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
								Should(
									SatisfyAll(
										HaveResponseType(ResponseTypeRESOLVED),
										HaveReturnCode(dns.RcodeSuccess),
										BeDNSRecord("example.com.", A, "123.122.121.120"),
										HaveTTL(BeNumerically("==", 300)),
									),
								)

							Expect(m.Calls).Should(HaveLen(1))
						})

						By("second request", func() {
							Eventually(sut.Resolve).
								WithContext(ctx).
								WithArguments(newRequest("example.com.", A)).
								Should(
									SatisfyAll(
										HaveResponseType(ResponseTypeCACHED),
										HaveReturnCode(dns.RcodeSuccess),
										BeDNSRecord("example.com.", A, "123.122.121.120"),
										// ttl is smaller
										HaveTTL(BeNumerically("<=", 299)),
									),
								)

							// still one call to upstream
							Expect(m.Calls).Should(HaveLen(1))
						})
					})
				})

				Context("AAAA query", func() {
					BeforeEach(func() {
						mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 123,
							AAAA, "2001:0db8:85a3:08d3:1319:8a2e:0370:7344")
					})

					It("should cache response and use min caching time as TTL", func() {
						By("first request", func() {
							Expect(sut.Resolve(ctx, newRequest("example.com.", AAAA))).
								Should(
									SatisfyAll(
										HaveResponseType(ResponseTypeRESOLVED),
										HaveReturnCode(dns.RcodeSuccess),
										BeDNSRecord("example.com.", AAAA, "2001:db8:85a3:8d3:1319:8a2e:370:7344"),
										HaveTTL(BeNumerically("==", 300)),
									),
								)
							Expect(m.Calls).Should(HaveLen(1))
						})

						By("second request", func() {
							Eventually(sut.Resolve).
								WithContext(ctx).
								WithArguments(newRequest("example.com.", AAAA)).
								Should(
									SatisfyAll(
										HaveResponseType(ResponseTypeCACHED),
										HaveReturnCode(dns.RcodeSuccess),
										BeDNSRecord("example.com.", AAAA, "2001:db8:85a3:8d3:1319:8a2e:370:7344"),
										// ttl is smaller
										HaveTTL(BeNumerically("<=", 299)),
									),
								)

							// still one call to upstream
							Expect(m.Calls).Should(HaveLen(1))
						})
					})
				})
			})
		})
		When("max caching time is defined", func() {
			BeforeEach(func() {
				mockAnswer, _ = util.NewMsgWithAnswer(
					"example.com.",
					1230,
					AAAA,
					"2001:0db8:85a3:08d3:1319:8a2e:0370:7344",
				)
			})
			Context("max caching time is negative -> caching is disabled", func() {
				BeforeEach(func() {
					sutConfig = config.Caching{
						MaxCachingTime: config.Duration(time.Minute * -1),
					}
				})

				It("Shouldn't cache any responses", func() {
					By("first request", func() {
						Expect(sut.Resolve(ctx, newRequest("example.com.", AAAA))).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeRESOLVED),
									HaveReturnCode(dns.RcodeSuccess),
									BeDNSRecord("example.com.", AAAA, "2001:db8:85a3:8d3:1319:8a2e:370:7344"),
									HaveTTL(BeNumerically("==", 1230)),
								),
							)
						Expect(m.Calls).Should(HaveLen(1))
					})

					By("second request", func() {
						Eventually(sut.Resolve).
							WithContext(ctx).
							WithArguments(newRequest("example.com.", AAAA)).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeRESOLVED),
									HaveReturnCode(dns.RcodeSuccess),
									BeDNSRecord("example.com.", AAAA, "2001:db8:85a3:8d3:1319:8a2e:370:7344"),
									// ttl is smaller
									HaveTTL(BeNumerically("==", 1230)),
								),
							)

						//  one more call to upstream
						Expect(m.Calls).Should(HaveLen(2))
					})
				})
			})

			Context("max caching time is positive", func() {
				BeforeEach(func() {
					sutConfig = config.Caching{
						MaxCachingTime: config.Duration(time.Minute * 4),
					}
				})
				It("should cache response and use max caching time as TTL if response TTL is bigger", func() {
					By("first request", func() {
						Expect(sut.Resolve(ctx, newRequest("example.com.", AAAA))).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeRESOLVED),
									HaveReturnCode(dns.RcodeSuccess),
									BeDNSRecord("example.com.",
										AAAA, "2001:db8:85a3:8d3:1319:8a2e:370:7344"),
									HaveTTL(BeNumerically("==", 240)),
								),
							)
					})

					By("second request", func() {
						Eventually(sut.Resolve).
							WithContext(ctx).
							WithArguments(newRequest("example.com.", AAAA)).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeCACHED),
									HaveReturnCode(dns.RcodeSuccess),
									BeDNSRecord("example.com.",
										AAAA, "2001:db8:85a3:8d3:1319:8a2e:370:7344"),
									// ttl is smaller
									HaveTTL(BeNumerically("<=", 239)),
								),
							)

						// still one call to upstream
						Expect(m.Calls).Should(HaveLen(1))
					})
				})
			})
		})
		When("Entry expires in cache", func() {
			BeforeEach(func() {
				mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 1, A, "1.1.1.1")
			})
			Context("max caching time is defined", func() {
				BeforeEach(func() {
					sutConfig = config.Caching{
						MaxCachingTime: config.Duration(time.Minute * 1),
					}
				})
				It("should resolve again when the cache still holds an expired entry", func() {
					By("first request", func() {
						Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeRESOLVED),
									HaveReturnCode(dns.RcodeSuccess),
									BeDNSRecord("example.com.",
										A, "1.1.1.1"),
									HaveTTL(BeNumerically("==", 1)),
								),
							)

						Expect(m.Calls).Should(HaveLen(1))
					})

					By("second request", func() {
						packed, err := mockAnswer.Pack()
						Expect(err).Should(Succeed())
						sut.resultCache = cacheMock
						for _, remaining := range []time.Duration{0, -time.Second} {
							cacheMock.On("GetContext", mock.Anything, mock.Anything).Return(&cachedAnswer{wire: packed}, remaining).Once()
							cacheMock.On("Put", mock.Anything, mock.Anything, time.Second).Once()
							Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
								Should(HaveResponseType(ResponseTypeRESOLVED))
						}
						Expect(m.Calls).Should(HaveLen(3))
					})
				})
			})
		})
	})

	Describe("Responses from trusted local sources", func() {
		BeforeEach(func() {
			mockAnswer, _ = util.NewMsgWithAnswer("router.home.lab.", 600, A, "192.168.2.1")
		})

		// the rebinding protection resolver sits above the cache and inspects
		// CACHED responses; storing answers from trusted local sources would
		// re-serve them re-labeled as CACHED and subject them to inspection
		DescribeTable("does not cache them, keeping their response type on repeat queries",
			func(rType ResponseType) {
				m = &mockResolver{}
				m.On("Resolve", mock.Anything).Return(&Response{Res: mockAnswer, RType: rType}, nil)
				sut.Next(m)

				By("first request", func() {
					Expect(sut.Resolve(ctx, newRequest("router.home.lab.", A))).
						Should(SatisfyAll(
							HaveResponseType(rType),
							BeDNSRecord("router.home.lab.", A, "192.168.2.1"),
						))

					Expect(m.Calls).Should(HaveLen(1))
				})

				By("second request", func() {
					Expect(sut.Resolve(ctx, newRequest("router.home.lab.", A))).
						Should(SatisfyAll(
							HaveResponseType(rType),
							BeDNSRecord("router.home.lab.", A, "192.168.2.1"),
						))

					// served fresh, not from the cache
					Expect(m.Calls).Should(HaveLen(2))
				})
			},
			Entry("conditional upstream", ResponseTypeCONDITIONAL),
			Entry("special-use domain", ResponseTypeSPECIAL),
		)

		It("does not cache DNS64-synthesized answers without their trusted origin", func() {
			m = &mockResolver{}
			m.On("Resolve", mock.Anything).Return(&Response{Res: mockAnswer, RType: ResponseTypeSYNTHESIZED}, nil)
			sut.Next(m)

			By("first request", func() {
				Expect(sut.Resolve(ctx, newRequest("router.home.lab.", A))).
					Should(HaveResponseType(ResponseTypeSYNTHESIZED))

				Expect(m.Calls).Should(HaveLen(1))
			})

			By("second request", func() {
				Expect(sut.Resolve(ctx, newRequest("router.home.lab.", A))).
					Should(HaveResponseType(ResponseTypeSYNTHESIZED))

				Expect(m.Calls).Should(HaveLen(2))
			})
		})

		It("does not prefetch DNS64-synthesized answers", func() {
			m.ResolveFn = func(_ context.Context, _ *Request) (*Response, error) {
				return &Response{Res: mockAnswer, RType: ResponseTypeSYNTHESIZED}, nil
			}
			packed, ttl := sut.reloadCacheEntry(ctx, util.GenerateCacheKey(AAAA, "example.com"))
			Expect(packed).Should(BeNil())
			Expect(ttl).Should(BeZero())
		})
	})

	DescribeTable("rejects incomplete or checking-disabled cache entries",
		func(rcode int, truncated, cd bool) {
			calls := 0
			m.ResolveFn = func(_ context.Context, req *Request) (*Response, error) {
				calls++
				msg := new(dns.Msg)
				msg.SetReply(req.Req)
				if calls == 1 {
					msg.Rcode, msg.Truncated, msg.CheckingDisabled = rcode, truncated, cd
				} else {
					msg.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{
						Name: "example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300,
					}, A: net.IPv4(192, 0, 2, 1)}}
				}

				return &Response{Res: msg, RType: ResponseTypeRESOLVED}, nil
			}
			first, err := sut.Resolve(ctx, newRequest("example.com.", A))
			Expect(err).Should(Succeed())
			Expect(first.Res.Rcode).Should(Equal(rcode))
			Expect(sut.EntryCount()).Should(BeZero())
			second, err := sut.Resolve(ctx, newRequest("example.com.", A))
			Expect(err).Should(Succeed())
			Expect(second).Should(SatisfyAll(HaveResponseType(ResponseTypeRESOLVED), HaveReturnCode(dns.RcodeSuccess)))
			Expect(calls).Should(Equal(2))
			Expect(sut.EntryCount()).Should(Equal(1))
		},
		Entry("NOERROR with TC", dns.RcodeSuccess, true, false),
		Entry("NOERROR with CD", dns.RcodeSuccess, false, true),
		Entry("NOERROR with TC and CD", dns.RcodeSuccess, true, true),
		Entry("NXDOMAIN with TC", dns.RcodeNameError, true, false),
		Entry("NXDOMAIN with CD", dns.RcodeNameError, false, true),
		Entry("NXDOMAIN with TC and CD", dns.RcodeNameError, true, true),
	)

	Describe("Negative cache (caching if upstream resolver returns NXDOMAIN)", func() {
		Context("Caching if upstream resolver returns NXDOMAIN", func() {
			When("Upstream resolver returns NXDOMAIN with caching", func() {
				BeforeEach(func() {
					mockAnswer.Rcode = dns.RcodeNameError
				})

				It("response should be cached", func() {
					By("default config should enable negative caching", func() {
						Expect(sutConfig.CacheTimeNegative).Should(BeNumerically(">", 0))
					})

					By("first request", func() {
						Expect(sut.Resolve(ctx, newRequest("example.com.", AAAA))).
							Should(SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeNameError),
								HaveNoAnswer(),
							))

						Expect(m.Calls).Should(HaveLen(1))
					})

					By("second request", func() {
						Eventually(sut.Resolve).
							WithContext(ctx).
							WithArguments(newRequest("example.com.", AAAA)).
							Should(SatisfyAll(
								HaveResponseType(ResponseTypeCACHED),
								HaveReason("CACHED NEGATIVE"),
								HaveReturnCode(dns.RcodeNameError),
								HaveNoAnswer(),
							))

						// still one call to resolver
						Expect(m.Calls).Should(HaveLen(1))
					})
				})
			})
			When("Upstream resolver returns NXDOMAIN without caching", func() {
				BeforeEach(func() {
					mockAnswer.Rcode = dns.RcodeNameError
					sutConfig = config.Caching{
						CacheTimeNegative: config.Duration(time.Minute * -1),
					}
				})

				It("response shouldn't be cached", func() {
					By("first request", func() {
						Expect(sut.Resolve(ctx, newRequest("example.com.", AAAA))).
							Should(SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeNameError),
								HaveNoAnswer(),
							))

						Expect(m.Calls).Should(HaveLen(1))
					})

					By("second request", func() {
						Eventually(sut.Resolve).
							WithContext(ctx).
							WithArguments(newRequest("example.com.", AAAA)).
							Should(SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReason(""),
								HaveReturnCode(dns.RcodeNameError),
								HaveNoAnswer(),
							))

						// one more call to upstream
						Expect(m.Calls).Should(HaveLen(2))
					})
				})
			})
		})
		Context("Caching if upstream resolver returns empty result", func() {
			When("Upstream resolver returns empty result with caching", func() {
				BeforeEach(func() {
					mockAnswer.Rcode = dns.RcodeSuccess
					mockAnswer.Answer = make([]dns.RR, 0)
				})

				It("response should be cached", func() {
					By("first request", func() {
						Expect(sut.Resolve(ctx, newRequest("example.com.", AAAA))).
							Should(SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
								HaveNoAnswer(),
							))

						Expect(m.Calls).Should(HaveLen(1))
					})

					By("second request", func() {
						Eventually(sut.Resolve).
							WithContext(ctx).
							WithArguments(newRequest("example.com.", AAAA)).
							Should(SatisfyAll(
								HaveResponseType(ResponseTypeCACHED),
								HaveReason("CACHED"),
								HaveReturnCode(dns.RcodeSuccess),
								HaveNoAnswer(),
							))

						// still one call to resolver
						Expect(m.Calls).Should(HaveLen(1))
					})
				})
			})
		})
	})

	Describe("Not A / AAAA queries should also be cached", func() {
		When("MX query will be performed", func() {
			BeforeEach(func() {
				mockAnswer, _ = util.NewMsgWithAnswer("google.de.", 180, MX, "10 alt1.aspmx.l.google.com.")
			})
			It("Should be cached", func() {
				By("first request", func() {
					Expect(sut.Resolve(ctx, newRequest("google.de.", MX))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("google.de.", MX, "alt1.aspmx.l.google.com."),
							HaveTTL(BeNumerically("==", 180)),
						))

					Expect(m.Calls).Should(HaveLen(1))
				})

				By("second request", func() {
					Eventually(sut.Resolve).
						WithContext(ctx).
						WithArguments(newRequest("google.de.", MX)).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeCACHED),
							HaveReason("CACHED"),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("google.de.", MX, "alt1.aspmx.l.google.com."),
							HaveTTL(BeNumerically("<=", 179)),
						))

					// still one call to resolver
					Expect(m.Calls).Should(HaveLen(1))
				})
			})
		})
	})

	Describe("Truncated responses should not be cached", func() {
		When("Some query returns truncated response", func() {
			BeforeEach(func() {
				mockAnswer, _ = util.NewMsgWithAnswer("google.de.", 180, A, "1.1.1.1")
				mockAnswer.Truncated = true
			})
			It("Should not be cached", func() {
				By("first request", func() {
					Expect(sut.Resolve(ctx, newRequest("google.de.", A))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("google.de.", A, "1.1.1.1"),
							HaveTTL(BeNumerically("==", 180)),
						))

					Expect(m.Calls).Should(HaveLen(1))
				})

				By("second request", func() {
					Expect(sut.Resolve(ctx, newRequest("google.de.", A))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("google.de.", A, "1.1.1.1"),
							HaveTTL(BeNumerically("==", 180)),
						))

					Expect(m.Calls).Should(HaveLen(2))
				})
			})
		})
	})

	Describe("Responses with CD flag should not be cached", func() {
		When("Some query returns response with CD flag", func() {
			BeforeEach(func() {
				mockAnswer, _ = util.NewMsgWithAnswer("google.de.", 180, A, "1.1.1.1")
				mockAnswer.CheckingDisabled = true
			})
			It("Should not be cached", func() {
				By("first request", func() {
					Expect(sut.Resolve(ctx, newRequest("google.de.", A))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("google.de.", A, "1.1.1.1"),
							HaveTTL(BeNumerically("==", 180)),
						))

					Expect(m.Calls).Should(HaveLen(1))
				})

				By("second request", func() {
					Expect(sut.Resolve(ctx, newRequest("google.de.", A))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("google.de.", A, "1.1.1.1"),
							HaveTTL(BeNumerically("==", 180)),
						))

					Expect(m.Calls).Should(HaveLen(2))
				})
			})
		})
	})

	Describe("A query with an EDNS option without an RFC should not use the cache", func() {
		BeforeEach(func() {
			mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 300, A, "192.0.2.1")
		})

		// Such an option is on a query because edns.forwardOptions names it, and an upstream may
		// answer by its value, as a filter does that knows each device behind a router
		It("is passed on for every value of the option, and its response is not cached", func() {
			device := func(id byte) *Request {
				request := newRequest("example.com.", A)
				request.Req.SetEdns0(1232, false)
				request.Req.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_LOCAL{Code: dns.EDNS0LOCALSTART, Data: []byte{id}}}

				return request
			}

			By("two devices", func() {
				Expect(sut.Resolve(ctx, device(1))).Should(HaveResponseType(ResponseTypeRESOLVED))
				Expect(sut.Resolve(ctx, device(2))).Should(HaveResponseType(ResponseTypeRESOLVED))

				Expect(m.Calls).Should(HaveLen(2))
			})

			By("a query without the option, whose response is cached", func() {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).Should(HaveResponseType(ResponseTypeRESOLVED))
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).Should(HaveResponseType(ResponseTypeCACHED))

				Expect(m.Calls).Should(HaveLen(3))
			})

			By("the first device again", func() {
				Expect(sut.Resolve(ctx, device(1))).Should(HaveResponseType(ResponseTypeRESOLVED))

				Expect(m.Calls).Should(HaveLen(4))
			})
		})

		It("answers a query with an option that has an RFC from the cache", func() {
			withDAU := func() *Request {
				request := newRequest("example.com.", A)
				request.Req.SetEdns0(1232, false)
				request.Req.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_DAU{Code: dns.EDNS0DAU, AlgCode: []uint8{dns.ED25519}}}

				return request
			}

			Expect(sut.Resolve(ctx, withDAU())).Should(HaveResponseType(ResponseTypeRESOLVED))
			Expect(sut.Resolve(ctx, withDAU())).Should(HaveResponseType(ResponseTypeCACHED))
		})
	})

	Describe("A request that is asked again bypasses the cache", func() {
		BeforeEach(func() {
			mockAnswer, _ = util.NewMsgWithAnswer("google.de.", 180, A, "1.1.1.1")
		})

		It("replaces the failed cached response with the new upstream response", func() {
			Expect(sut.Resolve(ctx, newRequest("google.de.", A))).Should(SatisfyAll(
				HaveResponseType(ResponseTypeRESOLVED), BeDNSRecord("google.de.", A, "1.1.1.1"),
			))
			Expect(m.Calls).Should(HaveLen(1))

			nextAnswer, err := util.NewMsgWithAnswer("google.de.", 180, A, "2.2.2.2")
			Expect(err).Should(Succeed())
			*mockAnswer = *nextAnswer
			again := newRequest("google.de.", A)
			again.AskedAgain = true
			Expect(sut.Resolve(ctx, again)).Should(SatisfyAll(
				HaveResponseType(ResponseTypeRESOLVED), BeDNSRecord("google.de.", A, "2.2.2.2"),
			))
			Expect(m.Calls).Should(HaveLen(2))

			Expect(sut.Resolve(ctx, newRequest("google.de.", A))).Should(SatisfyAll(
				HaveResponseType(ResponseTypeCACHED), BeDNSRecord("google.de.", A, "2.2.2.2"),
			))
			Expect(m.Calls).Should(HaveLen(2))
		})
	})

	Describe("EDNS pseudo records should not be cached", func() {
		When("Some query returns EDNS OPT RRs", func() {
			BeforeEach(func() {
				mockAnswer, _ = util.NewMsgWithAnswer("google.de.", 180, A, "1.1.1.1")
				opt := new(dns.OPT)
				opt.Hdr.Name = "."
				opt.Hdr.Rrtype = dns.TypeOPT
				opt.Option = append(opt.Option, &dns.EDNS0_COOKIE{Code: dns.EDNS0COOKIE, Cookie: "someclientcookie"})
				mockAnswer.Extra = append(mockAnswer.Extra, opt)
			})
			It("Should not be cached", func() {
				By("first request", func() {
					Expect(sut.Resolve(ctx, newRequest("google.de.", A))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("google.de.", A, "1.1.1.1"),
							HaveTTL(BeNumerically("==", 180)),
							// original response has one ENDS0 Opt
							WithTransform(ToExtra,
								SatisfyAll(
									HaveLen(1),
								)),
						))

					Expect(m.Calls).Should(HaveLen(1))
				})

				By("second request", func() {
					Eventually(sut.Resolve).
						WithContext(ctx).
						WithArguments(newRequest("google.de.", A)).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeCACHED),
							HaveReason("CACHED"),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("google.de.", A, "1.1.1.1"),
							HaveTTL(BeNumerically("<=", 179)),
							// cached response is without EDNS RRs
							WithTransform(ToExtra,
								SatisfyAll(
									BeEmpty(),
								)),
						))

					// still one call to resolver
					Expect(m.Calls).Should(HaveLen(1))
				})
			})
		})
	})

	Context("isRequestCacheable", func() {
		var request *Request
		When("request is not cacheable", func() {
			BeforeEach(func() {
				request = newRequest("example.com.", A)
				e := new(dns.EDNS0_SUBNET)
				e.SourceScope = 0
				e.Address = net.ParseIP("192.168.0.0")
				e.Family = 1
				e.SourceNetmask = 24
				util.SetEdns0Option(request.Req, e)
			})

			It("should return false", func() {
				Expect(sut.isRequestCacheable(request)).
					Should(BeFalse())
			})
		})
		When("ECS specifies a single client", func() {
			BeforeEach(func() {
				request = newRequest("example.com.", A)
				e := new(dns.EDNS0_SUBNET)
				e.SourceScope = 0
				e.Address = net.ParseIP("192.168.0.10")
				e.Family = 1
				e.SourceNetmask = 32
				util.SetEdns0Option(request.Req, e)
			})

			It("should still return false", func() {
				Expect(sut.isRequestCacheable(request)).
					Should(BeFalse())
			})
		})
	})

	Describe("Client-specific cache views", func() {
		It("does not share answers between upstream groups, including through a chained resolver", func() {
			firstAnswer, err := util.NewMsgWithAnswer("example.com.", 300, A, "192.0.2.1")
			Expect(err).Should(Succeed())
			secondAnswer, err := util.NewMsgWithAnswer("example.com.", 300, A, "192.0.2.2")
			Expect(err).Should(Succeed())
			first, second := &mockResolver{}, &mockResolver{}
			first.On("Resolve", mock.Anything).Return(&Response{Res: firstAnswer, RType: ResponseTypeRESOLVED}, nil)
			second.On("Resolve", mock.Anything).Return(&Response{Res: secondAnswer, RType: ResponseTypeRESOLVED}, nil)
			tree := &UpstreamTreeResolver{
				typed: withType(upstreamTreeResolverType),
				branches: map[string]Resolver{
					upstreamDefaultCfgName: first,
					"192.0.2.20":           second,
				},
			}
			Chain(sut, NewECSResolver(config.ECS{}), tree)

			for range 2 {
				Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "192.0.2.10"))).
					Should(SatisfyAll(HaveResponseType(ResponseTypeRESOLVED), BeDNSRecord("example.com.", A, "192.0.2.1")))
				Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "192.0.2.20"))).
					Should(SatisfyAll(HaveResponseType(ResponseTypeRESOLVED), BeDNSRecord("example.com.", A, "192.0.2.2")))
			}
			Expect(sut.EntryCount()).Should(BeZero())
		})

		DescribeTable("does not share answers between ECS clients",
			func(firstIP, secondIP string, mask uint8, generated bool) {
				if generated {
					ecsCfg := config.ECS{}
					if net.ParseIP(firstIP).To4() != nil {
						ecsCfg.IPv4Mask = config.ECSv4Mask(mask)
					} else {
						ecsCfg.IPv6Mask = config.ECSv6Mask(mask)
					}
					Chain(sut, NewECSResolver(ecsCfg), m)
				}
				m.ResolveFn = func(_ context.Context, req *Request) (*Response, error) {
					ecs := util.GetEdns0Option[*dns.EDNS0_SUBNET](req.Req)
					answer, err := util.NewMsgWithAnswer("example.com.", 300, A, "192.0.2.1")
					Expect(err).Should(Succeed())
					if ecs.Address.Equal(net.ParseIP(secondIP)) {
						answer, err = util.NewMsgWithAnswer("example.com.", 300, A, "192.0.2.2")
						Expect(err).Should(Succeed())
					}

					return &Response{Res: answer, RType: ResponseTypeRESOLVED}, nil
				}
				for range 2 {
					for i, ip := range []string{firstIP, secondIP} {
						req := newRequestWithClient("example.com.", A, ip)
						if !generated {
							addEcsOption(req.Req, net.ParseIP(ip), mask)
						}
						Expect(sut.Resolve(ctx, req)).Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							BeDNSRecord("example.com.", A, fmt.Sprintf("192.0.2.%d", i+1)),
						))
					}
				}
				Expect(sut.EntryCount()).Should(BeZero())
			},
			Entry("IPv4 full prefixes", "198.51.100.1", "198.51.100.2", uint8(32), false),
			Entry("IPv4 partial prefixes", "198.51.100.0", "203.0.113.0", uint8(24), false),
			Entry("IPv6 full prefixes", "2001:db8::1", "2001:db8::2", uint8(128), false),
			Entry("server-generated IPv4 full prefixes", "198.51.100.1", "198.51.100.2", uint8(32), true),
			Entry("server-generated IPv4 partial prefixes", "198.51.100.0", "203.0.113.0", uint8(24), true),
			Entry("server-generated IPv6 full prefixes", "2001:db8::1", "2001:db8::2", uint8(128), true),
		)
	})

	Describe("Request with excluded suffix should not be cached", func() {
		var domain string
		var request *Request
		var exclude []string

		JustBeforeEach(func() {
			sutConfig = config.Caching{Exclude: exclude}
			mockAnswer, _ = util.NewMsgWithAnswer(domain, 1000, A, "10.0.0.1")
			request = newRequest(domain, A)
			sut, _ = NewCachingResolver(ctx, sutConfig, config.DNSSEC{})
			m.ResponseFn = func(*dns.Msg) *dns.Msg { return mockAnswer }
			cacheMock.On("GetContext", mock.Anything, mock.Anything).Maybe().Return((*cachedAnswer)(nil), 10*time.Second)
			cacheMock.On("Put", mock.Anything, mock.Anything, mock.Anything).Maybe().Return()
			sut.Next(m)
			sut.resultCache = cacheMock
		})

		When("Exclude settings are wrong", func() {
			It("should fail", func() {
				_, err := NewCachingResolver(ctx, config.Caching{Exclude: []string{"/[]/"}}, config.DNSSEC{})
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("cache exclusion configuration '/[]/' fail because"))
			})
		})

		When("Exclude settings are wrong because of missing slashes", func() {
			It("should fail", func() {
				_, err := NewCachingResolver(ctx, config.Caching{Exclude: []string{"lan"}}, config.DNSSEC{})
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("cache exclusion configuration 'lan' fail because of missing slashes"))
			})
		})

		When("Query name match any in Exclude setting", func() {
			BeforeEach(func() {
				domain = "internal.lan."
				exclude = []string{"/lan/"}
			})
			It("should not call cache", func() {
				Expect(sut.Resolve(ctx, request)).Should(HaveResponseType(ResponseTypeRESOLVED))
				Expect(m.Calls).Should(HaveLen(1))
				Expect(cacheMock.Calls).Should(BeEmpty())
			})
		})

		When("Query match any regex Exclude setting", func() {
			BeforeEach(func() {
				domain = "api.company.com.jp."
				exclude = []string{"/^.*\\.company\\.(net|com)\\.(jp|es|fr)$/"}
			})
			It("should not call cache", func() {
				Expect(sut.Resolve(ctx, request)).Should(HaveResponseType(ResponseTypeRESOLVED))
				Expect(m.Calls).Should(HaveLen(1))
				Expect(cacheMock.Calls).Should(BeEmpty())
			})
		})

		When("Query name doesn't match any in Exclude setting", func() {
			BeforeEach(func() {
				domain = "example.com."
				exclude = []string{"/lan/"}
			})
			It("should call cache", func() {
				Expect(sut.Resolve(ctx, request)).Should(HaveResponseType(ResponseTypeRESOLVED))
				Expect(m.Calls).Should(HaveLen(1))
				Expect(cacheMock.Calls).Should(HaveLen(2))
			})
		})

		When("There is no expressions in Exclude setting", func() {
			BeforeEach(func() {
				domain = "internal.lan."
				exclude = []string{}
			})
			It("should call cache", func() {
				Expect(sut.Resolve(ctx, request)).Should(HaveResponseType(ResponseTypeRESOLVED))
				Expect(m.Calls).Should(HaveLen(1))
				Expect(cacheMock.Calls).Should(HaveLen(2))
			})
		})
	})

	Describe("Flushing the cache", func() {
		It("publishes the empty cache size", func() {
			mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 600, A, "192.0.2.1")
			Expect(sut.Resolve(ctx, newRequest("example.com.", A))).Should(HaveResponseType(ResponseTypeRESOLVED))

			sizes := make(chan int, 1)
			Expect(Bus().SubscribeOnce(CachingResultCacheChanged, func(size int) { sizes <- size })).Should(Succeed())

			sut.FlushCaches(ctx)

			Expect(sizes).Should(Receive(Equal(0)))
		})
	})

	Describe("TTLs of the authority and additional section", func() {
		authorityTTL := func(res *Response) uint32 { return res.Res.Ns[0].Header().Ttl }
		additionalTTL := func(res *Response) uint32 { return res.Res.Extra[0].Header().Ttl }

		When("a cached NXDOMAIN response is returned", func() {
			BeforeEach(func() {
				soa, err := dns.NewRR("example.com. 3600 IN SOA ns.example.com. mail.example.com. 1 2 3 4 5")
				Expect(err).Should(Succeed())

				mockAnswer = new(dns.Msg)
				mockAnswer.Rcode = dns.RcodeNameError
				mockAnswer.Ns = []dns.RR{soa}
			})

			It("should count the SOA TTL down", func() {
				By("first request", func() {
					Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeNameError),
							WithTransform(authorityTTL, BeNumerically("==", 5)),
						))
				})

				By("second request", func() {
					// A stub resolver derives its negative caching time from the SOA TTL
					// (RFC 2308), so repeating the upstream value keeps the answer alive
					// downstream long after this cache entry has expired.
					Eventually(sut.Resolve, "2s").
						WithContext(ctx).
						WithArguments(newRequest("example.com.", A)).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeCACHED),
							HaveReturnCode(dns.RcodeNameError),
							WithTransform(authorityTTL, BeNumerically("<", 5)),
						))

					Expect(m.Calls).Should(HaveLen(1))
				})
			})
		})

		When("a cached NXDOMAIN response carries a CNAME chain", func() {
			BeforeEach(func() {
				cname, err := dns.NewRR("example.com. 60 IN CNAME gone.example.net.")
				Expect(err).Should(Succeed())
				soa, err := dns.NewRR("example.net. 3600 IN SOA ns.example.net. mail.example.net. 1 2 3 4 5")
				Expect(err).Should(Succeed())

				mockAnswer = new(dns.Msg)
				mockAnswer.Rcode = dns.RcodeNameError
				mockAnswer.Answer = []dns.RR{cname}
				mockAnswer.Ns = []dns.RR{soa}
			})

			It("should count the SOA TTL down", func() {
				By("first request", func() {
					Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeNameError),
							WithTransform(authorityTTL, BeNumerically("==", 5)),
						))
				})

				By("second request", func() {
					// The authority limit also bounds entries carrying an alias chain.
					Eventually(sut.Resolve, "2s").
						WithContext(ctx).
						WithArguments(newRequest("example.com.", A)).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeCACHED),
							HaveReturnCode(dns.RcodeNameError),
							HaveTTL(BeNumerically("<", 60)),
							WithTransform(authorityTTL, BeNumerically("<", 5)),
						))

					Expect(m.Calls).Should(HaveLen(1))
				})
			})
		})

		When("a cached response carries authority and additional records", func() {
			BeforeEach(func() {
				mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 3600, A, "123.122.121.120")

				ns, err := dns.NewRR("example.com. 3600 IN NS ns.example.com.")
				Expect(err).Should(Succeed())
				glue, err := dns.NewRR("ns.example.com. 3600 IN A 123.122.121.1")
				Expect(err).Should(Succeed())

				mockAnswer.Ns = []dns.RR{ns}
				mockAnswer.Extra = []dns.RR{glue}
			})

			It("should count their TTLs down together with the answer", func() {
				By("first request", func() {
					Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveTTL(BeNumerically("==", 3600)),
							WithTransform(authorityTTL, BeNumerically("==", 3600)),
							WithTransform(additionalTTL, BeNumerically("==", 3600)),
						))
				})

				By("second request", func() {
					Eventually(sut.Resolve, "2s").
						WithContext(ctx).
						WithArguments(newRequest("example.com.", A)).
						Should(SatisfyAll(
							HaveResponseType(ResponseTypeCACHED),
							HaveTTL(BeNumerically("<", 3600)),
							WithTransform(authorityTTL, BeNumerically("<", 3600)),
							WithTransform(additionalTTL, BeNumerically("<", 3600)),
						))

					Expect(m.Calls).Should(HaveLen(1))
				})
			})
		})

		When("a message carries an OPT record", func() {
			It("should not touch its TTL field", func() {
				a, err := dns.NewRR("example.com. 3600 IN A 123.122.121.120")
				Expect(err).Should(Succeed())

				// An OPT record stores the extended rcode and flags in the TTL field,
				// so ageing it like a lifetime would corrupt them.
				opt := new(dns.OPT)
				opt.Hdr.Name = "."
				opt.Hdr.Rrtype = dns.TypeOPT
				opt.SetDo()
				optHeaderBefore := opt.Hdr.Ttl

				msg := new(dns.Msg)
				msg.Answer = []dns.RR{a}
				msg.Extra = []dns.RR{opt}

				sut.setTTLInCachedResponse(msg, 3000*time.Second)

				Expect(msg.Answer[0].Header().Ttl).Should(BeNumerically("==", 3000))
				Expect(opt.Hdr.Ttl).Should(Equal(optHeaderBefore))
				Expect(opt.Do()).Should(BeTrue())
			})
		})
	})
})
