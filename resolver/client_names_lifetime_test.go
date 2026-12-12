package resolver

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestClientNamesRespectResponseLifetime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		records []string
		soa     string
		wantTTL time.Duration
	}{
		{name: "positive", records: []string{"reverse.example. 2 IN PTR old.example."}, wantTTL: 2 * time.Second},
		{name: "positive chain", records: []string{"reverse.example. 1 IN CNAME alias.example.", "alias.example. 300 IN PTR old.example."}, wantTTL: time.Second},
		{name: "zero positive", records: []string{"reverse.example. 0 IN PTR old.example."}},
		{name: "zero chain", records: []string{"reverse.example. 0 IN CNAME alias.example.", "alias.example. 300 IN PTR old.example."}},
		{name: "positive cap", records: []string{"reverse.example. 7200 IN PTR old.example."}, wantTTL: time.Hour},
		{name: "NODATA", soa: "example. 300 IN SOA ns.example. hostmaster.example. 1 1 1 1 2", wantTTL: 2 * time.Second},
		{name: "NODATA chain", records: []string{"reverse.example. 1 IN CNAME alias.example."}, soa: "example. 300 IN SOA ns.example. hostmaster.example. 1 1 1 1 2", wantTTL: time.Second},
		{name: "NODATA without SOA"},
		{name: "NODATA zero minimum", soa: "example. 300 IN SOA ns.example. hostmaster.example. 1 1 1 1 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil)
				require.NoError(t, err)
				var answers, authority []dns.RR
				for _, record := range tc.records {
					rr, parseErr := dns.NewRR(record)
					require.NoError(t, parseErr)
					answers = append(answers, rr)
				}
				if tc.soa != "" {
					rr, parseErr := dns.NewRR(tc.soa)
					require.NoError(t, parseErr)
					authority = []dns.RR{rr}
				}
				recovered, err := dns.NewRR("reverse.example. 60 IN PTR recovered.example.")
				require.NoError(t, err)
				calls := 0
				client.externalResolver = cacheMissBackend{resolve: func(_ context.Context, request *model.Request) (*model.Response, error) {
					calls++
					message := new(dns.Msg).SetReply(request.Req)
					if calls == 1 {
						message.Answer, message.Ns = answers, authority
					} else {
						message.Answer = []dns.RR{recovered}
					}

					return &model.Response{Res: message}, nil
				}}
				request := &model.Request{ClientIP: net.ParseIP("192.0.2.10")}
				first := client.getClientNames(t.Context(), request)
				if tc.wantTTL > 0 {
					require.Equal(t, first, client.getClientNames(t.Context(), request))
					require.Equal(t, 1, calls)
					time.Sleep(tc.wantTTL + time.Millisecond)
				}
				require.Equal(t, []string{"recovered.example"}, client.getClientNames(t.Context(), request))
				require.Equal(t, 2, calls)
			})
		})
	}
}
