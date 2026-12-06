package server

import (
	"context"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/helpertest/dnstest"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestSUDNLocalZoneOverrides(t *testing.T) {
	upstream := &dnstest.MockUDPUpstreamServer{}
	upstream.WithAnswerRR("_ldap._tcp.default.service.arpa. 60 IN SRV 0 0 389 ldap.example.")
	t.Cleanup(upstream.Close)
	cfg, err := config.WithDefaults[config.Config]()
	require.NoError(t, err)
	cfg.QueryLog.Type = config.QueryLogTypeNone
	cfg.Upstreams.Groups = map[string][]config.Upstream{"default": {upstream.Start()}}
	cfg.Conditional.Mapping.Upstreams = map[string][]config.Upstream{"default.service.arpa": cfg.Upstreams.Groups["default"]}
	cfg.CustomDNS.Mapping = config.CustomDNSMapping{"host.service.arpa": {&dns.A{A: []byte{192, 0, 2, 1}}}}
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
	upstream.ResetCallCount()
	response, err := chain.Resolve(ctx, &model.Request{Req: new(dns.Msg).SetQuestion("_ldap._tcp.default.service.arpa.", dns.TypeSRV)})
	require.NoError(t, err)
	require.Len(t, response.Res.Answer, 1)
	record, ok := response.Res.Answer[0].(*dns.SRV)
	require.True(t, ok)
	require.Equal(t, "ldap.example.", record.Target)
	response, err = chain.Resolve(ctx, &model.Request{Req: new(dns.Msg).SetQuestion("host.service.arpa.", dns.TypeA)})
	require.NoError(t, err)
	require.Equal(t, model.ResponseTypeCUSTOMDNS, response.RType)
	require.Len(t, response.Res.Answer, 1)
	require.Equal(t, 1, upstream.GetCallCount())
}
