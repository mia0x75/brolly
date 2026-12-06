package server

import (
	"context"
	"net"
	"sync/atomic"
	"time"

	"github.com/creasty/defaults"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/helpertest/dnstest"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Validating DNS64 chain", func() {
	It("preserves IP and domain blocks before synthesis", func(ctx context.Context) {
		upstream := dnstest.NewMockUDPUpstreamServer().WithAnswerFn(func(q *dns.Msg) *dns.Msg {
			m := new(dns.Msg).SetReply(q)
			if q.Question[0].Qtype == dns.TypeA {
				m.Answer = []dns.RR{&dns.A{
					Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
					A:   net.ParseIP("192.0.2.10"),
				}}
			}

			return m
		})
		cfg, err := config.WithDefaults[config.Config]()
		Expect(err).Should(Succeed())
		cfg.Ports.DNS = nil
		cfg.DNS64.Enable = true
		cfg.Upstreams.Groups = map[string][]config.Upstream{"default": {upstream.Start()}}
		cfg.Blocking.Denylists = map[string][]config.BytesSource{
			"default": {config.TextBytesSource("192.0.2.10", "blocked.example")},
		}
		cfg.Blocking.ClientGroupsBlock = map[string][]string{"default": {"default"}}
		srv, err := NewServer(ctx, &cfg)
		Expect(err).Should(Succeed())
		DeferCleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			Expect(srv.Stop(stopCtx)).Should(Succeed())
		})

		for _, name := range []string{"host.example.", "blocked.example."} {
			for _, qtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
				q := new(dns.Msg).SetQuestion(name, qtype)
				response, err := srv.queryResolver.Resolve(ctx, &model.Request{Req: q})
				Expect(err).Should(Succeed())
				Expect(response.RType).Should(Equal(model.ResponseTypeBLOCKED))
				Expect(response.Res.Question).Should(Equal(q.Question))
				if qtype == dns.TypeAAAA {
					for _, rr := range response.Res.Answer {
						Expect(rr).ShouldNot(BeAssignableToTypeOf(&dns.A{}))
					}
				}
			}
		}
	})

	It("finishes validation retries before synthesis and synthesizes from cached inputs", func(ctx context.Context) {
		const allowed, anchored = "outside.example.com.", "signed.example.com."
		var allowedA, anchoredAAAA, anchoredA atomic.Int32
		upstream := dnstest.NewMockUDPUpstreamServer().WithAnswerFn(func(q *dns.Msg) *dns.Msg {
			m := new(dns.Msg).SetReply(q)
			question := q.Question[0]
			switch question.Qtype {
			case dns.TypeAAAA:
				if question.Name == anchored {
					anchoredAAAA.Add(1)
				}
			case dns.TypeA:
				switch question.Name {
				case allowed:
					allowedA.Add(1)
				case anchored:
					anchoredA.Add(1)
				}
				m.Answer = []dns.RR{&dns.A{
					Hdr: dns.RR_Header{Name: question.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
					A:   net.IPv4(192, 0, 2, 1),
				}}
			}

			return m
		})
		var cfg config.Config
		Expect(defaults.Set(&cfg)).Should(Succeed())
		cfg.Ports.DNS = nil
		cfg.DNS64.Enable = true
		cfg.DNSSEC.Validate = true
		cfg.DNSSEC.TrustAnchors = []string{anchored + " 300 IN DNSKEY 257 3 8 AwEAAaz/tAm8yTn4Mfeh5eyI96WSVexTBAvkMgJzkKTOiW1vkIbzxeF3"}
		cfg.Upstreams.Groups = map[string][]config.Upstream{"default": {upstream.Start()}}
		cfg.Conditional.Mapping.Upstreams = map[string][]config.Upstream{"private.signed.example.com": cfg.Upstreams.Groups["default"]}
		DeferCleanup(upstream.Close)

		srv, err := NewServer(ctx, &cfg)
		Expect(err).Should(Succeed())
		DeferCleanup(func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			Expect(srv.Stop(stopCtx)).Should(Succeed())
		})

		query := func(name string, do, cd bool) *model.Response {
			q := new(dns.Msg).SetQuestion(name, dns.TypeAAAA)
			q.SetEdns0(1232, do)
			q.CheckingDisabled = cd
			r, err := srv.queryResolver.Resolve(ctx, &model.Request{Req: q, Protocol: model.RequestProtocolUDP})
			Expect(err).Should(Succeed())

			return r
		}

		Expect(query(anchored, false, false).Res.Rcode).Should(Equal(dns.RcodeServerFailure))
		Expect(anchoredAAAA.Load()).Should(BeEquivalentTo(2))
		Expect(anchoredA.Load()).Should(BeZero())
		unchecked := query(anchored, true, true)
		Expect(unchecked.Res.Rcode).Should(Equal(dns.RcodeSuccess))
		Expect(unchecked.Res.Answer).Should(BeEmpty())
		Expect(anchoredA.Load()).Should(BeZero())
		cd := query(anchored, false, true)
		Expect(cd.RType).Should(Equal(model.ResponseTypeSYNTHESIZED))
		Expect(cd.Res.CheckingDisabled).Should(BeTrue())
		Expect(cd.Res.AuthenticatedData).Should(BeFalse())
		Expect(query("private.signed.example.com.", false, false).RType).Should(Equal(model.ResponseTypeSYNTHESIZED))
		for _, do := range []bool{false, true} {
			r := query(allowed, do, false)
			Expect(r.RType).Should(Equal(model.ResponseTypeSYNTHESIZED))
			Expect(r.Res.AuthenticatedData).Should(BeFalse())
			Expect(r.Res.Answer).Should(HaveLen(1))
			Expect(r.Res.Answer[0].(*dns.AAAA).AAAA.String()).Should(Equal("64:ff9b::c000:201"))
		}
		Expect(allowedA.Load()).Should(BeEquivalentTo(1))
	})
})
