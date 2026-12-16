package resolver

import (
	"context"
	"errors"
	"time"

	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/helpertest"
	. "github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
)

var _ = Describe("Conditional fallback caching", Label("conditionalCache"), func() {
	var (
		ctx         context.Context
		caching     *CachingResolver
		conditional *ConditionalUpstreamResolver
		internal    *mockResolver
		public      *mockResolver
	)

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)

		cfg, err := config.WithDefaults[config.Caching]()
		Expect(err).To(Succeed())
		cfg.Prefetching = true
		caching, err = NewCachingResolver(ctx, cfg, config.DNSSEC{})
		Expect(err).To(Succeed())

		internal = &mockResolver{ResponseFn: func(req *dns.Msg) *dns.Msg {
			return new(dns.Msg).SetReply(req)
		}}
		internal.On("Resolve", mock.Anything).Return(nil, nil)
		public, _ = newRecordingResolver(A, "192.0.2.1")
		conditional = &ConditionalUpstreamResolver{
			configurable: withConfig(&config.ConditionalUpstream{
				Rewrite: map[string]string{"source.test": "internal.test"}, FallbackUpstream: true,
			}),
			typed:   withType("conditional_upstream"),
			mapping: map[string]Resolver{"internal.test": internal},
		}
		Chain(caching, conditional, public)
	})

	It("preserves short conditional answer TTLs despite a higher cache minimum", func() {
		ttlCaching, err := NewCachingResolver(ctx, config.Caching{MinCachingTime: config.Duration(5 * time.Minute)}, config.DNSSEC{})
		Expect(err).To(Succeed())
		ttlCaching.Next(conditional)
		conditional.cfg.Rewrite = nil
		conditional.cfg.FallbackUpstream = false
		internal.ResponseFn = func(req *dns.Msg) *dns.Msg {
			msg, answerErr := util.NewMsgWithAnswer(req.Question[0].Name, 1, A, "192.0.2.2")
			Expect(answerErr).To(Succeed())

			return msg
		}
		for range 2 {
			request := newRequest("host.internal.test.", A)
			Expect(ttlCaching.isRequestCacheable(request)).To(BeTrue())
			Expect(ttlCaching.Resolve(ctx, request)).To(SatisfyAll(
				HaveResponseType(ResponseTypeCONDITIONAL), HaveTTL(Equal(uint32(1))),
			))
		}
		Expect(ttlCaching.EntryCount()).To(BeZero())
		Expect(internal.Calls).To(HaveLen(2))
		Expect(public.Calls).To(BeEmpty())
	})

	DescribeTable("preserves TTLs of incomplete public responses",
		func(truncated, checkingDisabled bool) {
			caching.cfg.MinCachingTime = config.Duration(5 * time.Minute)
			public.ResponseFn = func(req *dns.Msg) *dns.Msg {
				msg, err := util.NewMsgWithAnswer(req.Question[0].Name, 1, A, "192.0.2.1")
				Expect(err).To(Succeed())
				msg.Truncated, msg.CheckingDisabled = truncated, checkingDisabled

				return msg
			}
			public.ResolveFn = nil
			Expect(caching.Resolve(ctx, newRequest("host.other.test.", A))).To(HaveTTL(Equal(uint32(1))))
			Expect(caching.EntryCount()).To(BeZero())
		},
		Entry("truncated response", true, false),
		Entry("checking disabled response", false, true),
	)

	It("retries a recovered conditional upstream with only a default upstream branch", func() {
		upstream := NewMockUDPUpstreamServer().WithAnswerFn(func(req *dns.Msg) *dns.Msg {
			msg, err := util.NewMsgWithAnswer(req.Question[0].Name, 300, A, "192.0.2.1")
			Expect(err).To(Succeed())

			return msg
		})
		cfg := defaultUpstreamsConfig
		cfg.Groups = map[string][]config.Upstream{upstreamDefaultCfgName: {upstream.Start()}}
		branch, err := NewUpstreamTreeResolver(ctx, cfg, systemResolverBootstrap)
		Expect(err).To(Succeed())
		Expect(branch).NotTo(BeAssignableToTypeOf(&UpstreamTreeResolver{}))
		conditional.Next(branch)

		request := newRequest("Host.Source.Test.", A)
		original := request.Req
		Expect(caching.Resolve(ctx, request)).To(SatisfyAll(
			BeDNSRecord("Host.Source.Test.", A, "192.0.2.1"), HaveResponseType(ResponseTypeRESOLVED),
		))
		Expect(request.Req).To(BeIdenticalTo(original))
		Expect(request.Req.Question[0].Name).To(Equal("Host.Source.Test."))

		internal.ResponseFn = func(req *dns.Msg) *dns.Msg {
			Expect(req.Question[0].Name).To(Equal("host.internal.test."))
			msg, answerErr := util.NewMsgWithAnswer(req.Question[0].Name, 300, A, "192.0.2.2")
			Expect(answerErr).To(Succeed())

			return msg
		}
		Expect(caching.Resolve(ctx, request)).To(SatisfyAll(
			BeDNSRecord("Host.Source.Test.", A, "192.0.2.2"), HaveResponseType(ResponseTypeCONDITIONAL),
		))
		Expect(caching.EntryCount()).To(BeZero())
		Expect(request.Req).To(BeIdenticalTo(original))
	})

	It("ignores a previously cached public answer for a matching conditional query", func() {
		msg, err := util.NewMsgWithAnswer("host.source.test.", 300, A, "192.0.2.3")
		Expect(err).To(Succeed())
		packed, err := msg.Pack()
		Expect(err).To(Succeed())
		caching.resultCache.Put(util.GenerateCacheKey(A, "host.source.test"), &cachedAnswer{wire: packed}, time.Minute)

		Expect(caching.Resolve(ctx, newRequest("host.source.test.", A))).To(SatisfyAll(
			BeDNSRecord("host.source.test.", A, "192.0.2.1"), HaveResponseType(ResponseTypeRESOLVED),
		))
	})

	DescribeTable("uses the same rewrite and mapping rules for cache eligibility",
		func(name string, rewrites map[string]string, mapping string, fallback, cacheable bool) {
			conditional.cfg.Rewrite = rewrites
			conditional.cfg.FallbackUpstream = fallback
			conditional.mapping = map[string]Resolver{mapping: internal}
			request := newRequest(name, A)
			original, err := request.Req.Pack()
			Expect(err).To(Succeed())

			Expect(caching.isRequestCacheable(request)).To(Equal(cacheable))
			packed, err := request.Req.Pack()
			Expect(err).To(Succeed())
			Expect(packed).To(Equal(original))
		},
		Entry("rewritten mapping", "host.source.test.", map[string]string{"source.test": "internal.test"}, "internal.test", true, false),
		Entry("mixed case and FQDN rewrite target", "Host.Source.Test.", map[string]string{"source.test": "INTERNAL.TEST."}, "internal.test", true, false),
		Entry("most specific rewrite wins", "host.office.source.test.", map[string]string{"source.test": "other.test", "office.source.test": "internal.test"}, "internal.test", true, false),
		Entry("direct mapping can also fall back", "host.internal.test.", map[string]string{"source.test": "other.test"}, "internal.test", true, false),
		Entry("unqualified mapping", "printer.", map[string]string{"source.test": "internal.test"}, ".", true, false),
		Entry("unmatched query", "host.other.test.", map[string]string{"source.test": "internal.test"}, "internal.test", true, true),
		Entry("rewritten query without mapping", "host.source.test.", map[string]string{"source.test": "other.test"}, "internal.test", true, true),
		Entry("rewrite apex is not a rewrite match", "source.test.", map[string]string{"source.test": "internal.test"}, "internal.test", true, true),
		Entry("mapping respects label boundaries", "host.notinternal.test.", map[string]string{"source.test": "internal.test"}, "internal.test", true, true),
		Entry("escaped dot is not a mapping boundary", `host\.internal.test.`, map[string]string{"source.test": "internal.test"}, "internal.test", true, true),
		Entry("dot mapping does not match qualified names", "host.other.test.", map[string]string{"source.test": "internal.test"}, ".", true, true),
		Entry("fallback disabled", "host.source.test.", map[string]string{"source.test": "internal.test"}, "internal.test", false, true),
		Entry("fallback requires configured rewrites", "host.internal.test.", nil, "internal.test", true, true),
	)

	It("keeps caching public queries that match no conditional mapping", func() {
		for _, responseType := range []ResponseType{ResponseTypeRESOLVED, ResponseTypeCACHED} {
			Expect(caching.Resolve(ctx, newRequest("host.other.test.", A))).To(HaveResponseType(responseType))
		}
		Expect(caching.EntryCount()).To(Equal(1))
	})

	It("does not prefetch queries that may fall back", func() {
		packed, ttl := caching.reloadCacheEntry(ctx, util.GenerateCacheKey(A, "host.source.test"))
		Expect(packed).To(BeNil())
		Expect(ttl).To(BeZero())
		Expect(internal.Calls).To(BeEmpty())
		Expect(public.Calls).To(BeEmpty())
	})

	It("still prefetches queries that match no conditional mapping", func() {
		packed, ttl := caching.reloadCacheEntry(ctx, util.GenerateCacheKey(A, "host.other.test"))
		Expect(packed).NotTo(BeNil())
		Expect(ttl).To(BeNumerically(">", 0))
	})

	It("does not fall back when the conditional context is canceled", func() {
		parent, cancel := context.WithCancel(ctx)
		defer cancel()
		internal.ResolveFn = func(_ context.Context, _ *Request) (*Response, error) {
			cancel()

			return nil, parent.Err()
		}
		request := newRequest("host.source.test.", A)
		original := request.Req
		_, err := caching.Resolve(parent, request)
		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		Expect(public.Calls).To(BeEmpty())
		Expect(request.Req).To(BeIdenticalTo(original))
	})
})
