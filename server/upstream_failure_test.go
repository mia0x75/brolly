package server

import (
	"context"

	"github.com/creasty/defaults"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/helpertest/dnstest"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = DescribeTable("Internal upstream failures retain the client's question", func(rewrite bool) {
	upstream := dnstest.NewMockUDPUpstreamServer().WithAnswerFn(func(request *dns.Msg) *dns.Msg {
		response := new(dns.Msg).SetReply(request)
		if request.Question[0].Name != "example.com." {
			response.Rcode = dns.RcodeServerFailure
			response.SetEdns0(1232, false)
			util.SetEdns0Option(response, &dns.EDNS0_EDE{
				InfoCode: dns.ExtendedErrorCodeNetworkError, ExtraText: "internal lookup failed",
			})
		}

		return response
	}).Start()
	cfg := new(config.Config)
	defaults.MustSet(cfg)
	cfg.Ports.DNS = nil
	cfg.QueryLog.Type = config.QueryLogTypeNone
	cfg.Upstreams.Groups = map[string][]config.Upstream{"default": {upstream}}
	if rewrite {
		cfg.Conditional.Rewrite = map[string]string{"example.com": "example.net"}
		cfg.Conditional.Mapping.Upstreams = map[string][]config.Upstream{"example.net": {upstream}}
	} else {
		alias, err := dns.NewRR("alias.example.com. 60 IN CNAME target.example.net.")
		Expect(err).Should(Succeed())
		cfg.CustomDNS.Mapping = config.CustomDNSMapping{"alias.example.com": {alias}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	DeferCleanup(cancel)
	srv, err := NewServer(ctx, cfg)
	Expect(err).Should(Succeed())
	DeferCleanup(func() { Expect(srv.Stop(context.Background())).Should(Succeed()) })
	query := new(dns.Msg).SetQuestion("Alias.Example.Com.", dns.TypeA)
	query.Id = 1234
	query.SetEdns0(1232, false)
	response, err := srv.resolve(ctx, &model.Request{Req: query, Protocol: model.RequestProtocolTCP})
	Expect(err).Should(Succeed())
	Expect(response.Res.Rcode).Should(Equal(dns.RcodeServerFailure))
	Expect(response.Res.Id).Should(Equal(uint16(1234)))
	Expect(response.Res.Question).Should(Equal(query.Question))
	ede := util.GetEdns0Option[*dns.EDNS0_EDE](response.Res)
	Expect(ede).ShouldNot(BeNil())
	Expect(ede.InfoCode).Should(Equal(dns.ExtendedErrorCodeNetworkError))
	Expect(ede.ExtraText).Should(Equal("upstream: internal lookup failed"))
},
	Entry("conditional rewrite", true),
	Entry("custom CNAME", false),
)
