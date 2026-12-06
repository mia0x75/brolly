package server

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/helpertest/dnstest"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestCustomDNSClientViewCacheIsolation(t *testing.T) {
	upstream := &dnstest.MockUDPUpstreamServer{}
	upstream.WithAnswerRR("split.example. 300 IN A 203.0.113.1")
	t.Cleanup(upstream.Close)
	cfg, err := config.WithDefaults[config.Config]()
	require.NoError(t, err)
	cfg.QueryLog.Type = config.QueryLogTypeNone
	cfg.Upstreams.Groups = map[string][]config.Upstream{"default": {upstream.Start()}}
	cfg.Upstreams.Timeout = config.Duration(5 * time.Second)
	cfg.CustomDNS.ClientMapping = config.CustomDNSClientMapping{
		"laptop": {"split.example": {&dns.A{A: net.ParseIP("198.51.100.10")}}},
	}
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
	for _, tc := range []struct {
		name, address string
		responseType  model.ResponseType
	}{
		{name: "laptop", address: "198.51.100.10", responseType: model.ResponseTypeCUSTOMDNS},
		{name: "other", address: "203.0.113.1", responseType: model.ResponseTypeRESOLVED},
		{name: "other", address: "203.0.113.1", responseType: model.ResponseTypeCACHED},
		{name: "laptop", address: "198.51.100.10", responseType: model.ResponseTypeCUSTOMDNS},
	} {
		request := &model.Request{
			ClientIP: net.ParseIP("192.0.2.1"), RequestClientID: tc.name,
			Req: util.NewMsgWithQuestion("split.example.", dns.Type(dns.TypeA)),
		}
		response, err := chain.Resolve(ctx, request)
		require.NoError(t, err)
		require.Equal(t, tc.responseType, response.RType)
		require.Len(t, response.Res.Answer, 1)
		answer, ok := response.Res.Answer[0].(*dns.A)
		require.True(t, ok)
		require.Equal(t, tc.address, answer.A.String())
	}
	require.Equal(t, 1, upstream.GetCallCount(), "only the first query without a client mapping should reach upstream")
}
