package resolver

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/mia0x75/denyzer/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestFQDNClientAddressLifetime(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		aTTL, aaaaTTL, aliasTTL uint32
		failAAAA                bool
		wantTTL                 time.Duration
		wantIPs                 int
	}{
		{name: "short IPv4", aTTL: 1, aaaaTTL: 3600, aliasTTL: 3600, wantTTL: time.Second, wantIPs: 2},
		{name: "short IPv6", aTTL: 3600, aaaaTTL: 1, aliasTTL: 3600, wantTTL: time.Second, wantIPs: 2},
		{name: "short alias", aTTL: 3600, aaaaTTL: 3600, aliasTTL: 2, wantTTL: 2 * time.Second, wantIPs: 2},
		{name: "zero address", aTTL: 0, aaaaTTL: 3600, aliasTTL: 3600, wantTTL: defaultBlockingCleanUpInterval},
		{name: "zero alias", aTTL: 3600, aaaaTTL: 3600, aliasTTL: 0, wantTTL: defaultBlockingCleanUpInterval},
		{name: "failed IPv6", aTTL: 3600, aliasTTL: 3600, failAAAA: true, wantTTL: defaultBlockingCleanUpInterval, wantIPs: 1},
		{name: "short IPv4 with failed IPv6", aTTL: 1, aliasTTL: 3600, failAAAA: true, wantTTL: time.Second, wantIPs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &BlockingResolver{typed: withType("blocking")}
			upstream := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
				msg := new(dns.Msg).SetReply(req.Req)
				if req.Req.Question[0].Qtype == dns.TypeA {
					msg.Answer = []dns.RR{
						&dns.CNAME{Hdr: dns.RR_Header{Ttl: tc.aliasTTL}, Target: "target.example."},
						&dns.A{Hdr: dns.RR_Header{Ttl: tc.aTTL}, A: net.IPv4(192, 0, 2, 10)},
					}
				} else {
					if tc.failAAAA {
						return nil, errors.New("temporary IPv6 lookup failure")
					}
					msg.Answer = []dns.RR{&dns.AAAA{Hdr: dns.RR_Header{Ttl: tc.aaaaTTL}, AAAA: net.ParseIP("2001:db8::10")}}
				}

				return &model.Response{Res: msg}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			r.Next(upstream)
			ips, ttl := r.queryForFQIdentifierIPs(t.Context(), "device.example")
			require.Len(t, *ips, tc.wantIPs)
			require.Equal(t, tc.wantTTL, ttl)
		})
	}
}
