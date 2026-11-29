package resolver

import (
	"context"
	"net"
	"testing"

	"github.com/mia0x75/denyzer/config"
	"github.com/mia0x75/denyzer/model"
	"github.com/mia0x75/denyzer/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestECSPrivacyWithSingleFamilyMask(t *testing.T) {
	for name, clientIP := range map[string]net.IP{
		"other family":   net.ParseIP("2001:db8::1"),
		"unknown client": nil,
	} {
		t.Run(name, func(t *testing.T) {
			request := newRequest("privacy.test.", dns.Type(dns.TypeAAAA))
			request.ClientIP = clientIP
			request.Req.SetEdns0(1232, true)
			util.SetEdns0Option(request.Req, newEdnsSubnetOption(net.ParseIP("2001:db8:1::"), ecsFamilyIPv6, config.ECSv6Mask(64)))
			cookie := &dns.EDNS0_COOKIE{Code: dns.EDNS0COOKIE, Cookie: "0123456789abcdef"}
			util.SetEdns0Option(request.Req, cookie)
			r := NewECSResolver(config.ECS{IPv4Mask: 24})
			next := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
				require.Nil(t, util.GetEdns0Option[*dns.EDNS0_SUBNET](req.Req))
				require.True(t, req.Req.IsEdns0().Do())
				require.Equal(t, uint16(1232), req.Req.IsEdns0().UDPSize())
				require.Equal(t, cookie, util.GetEdns0Option[*dns.EDNS0_COOKIE](req.Req))

				return &model.Response{Res: new(dns.Msg).SetReply(req.Req)}, nil
			}}
			next.On("Resolve", mock.Anything).Return(nil, nil)
			r.Next(next)
			_, err := r.Resolve(t.Context(), request)
			require.NoError(t, err)
		})
	}
}
