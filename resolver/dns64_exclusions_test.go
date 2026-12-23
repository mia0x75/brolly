package resolver

import (
	"context"
	"net"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDNS64FiltersExcludedAAAAPrivately(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		addresses       []string
		clientValidates bool
		want            int
		modified        bool
		queries         int
	}{
		{"native then excluded", []string{"2001:db8::1", "::ffff:192.0.2.1"}, false, 1, true, 1},
		{"excluded then native", []string{"::1", "2001:db8::1"}, false, 1, true, 1},
		{"native signed answer", []string{"2001:db8::1"}, false, 1, false, 1},
		{"client validation bypass", []string{"2001:db8::1", "::1"}, true, 2, false, 1},
		{"all excluded without A data", []string{"::1"}, false, 0, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := new(dns.Msg).SetQuestion("alias.example.", dns.TypeAAAA)
			query.CheckingDisabled = tc.clientValidates
			query.SetEdns0(4096, tc.clientValidates)
			original := new(dns.Msg).SetReply(query)
			original.AuthenticatedData = true
			original.Answer = []dns.RR{
				&dns.CNAME{Hdr: dns.RR_Header{Name: "alias.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 300}, Target: "host.example."},
				&dns.RRSIG{Hdr: dns.RR_Header{Name: "alias.example.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300}, TypeCovered: dns.TypeCNAME},
			}
			for _, address := range tc.addresses {
				original.Answer = append(original.Answer, &dns.AAAA{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 300}, AAAA: net.ParseIP(address)})
			}
			original.Answer = append(original.Answer, &dns.RRSIG{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300}, TypeCovered: dns.TypeAAAA})
			before := original.String()
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
				if req.Req.Question[0].Qtype == dns.TypeAAAA {
					return &model.Response{Res: original}, nil
				}

				return &model.Response{Res: new(dns.Msg).SetReply(req.Req)}, nil
			}).Times(tc.queries)
			response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), &model.Request{Req: query})
			require.NoError(t, err)
			require.Len(t, util.ExtractRecords[*dns.AAAA](response.Res), tc.want)
			require.Equal(t, !tc.modified, response.Res.AuthenticatedData)
			signatures := util.ExtractRecords[*dns.RRSIG](response.Res)
			require.NotEmpty(t, signatures)
			require.Equal(t, dns.TypeCNAME, signatures[0].TypeCovered)
			if tc.modified {
				require.Len(t, signatures, 1)
			} else {
				require.Len(t, signatures, 2)
			}
			require.Equal(t, before, original.String())
		})
	}
}

func TestDNS64FiltersExcludedAAAAForAllRCodes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		rcode   int
		queries int
	}{
		{"NOERROR all excluded without A data", dns.RcodeSuccess, 2},
		{"REFUSED", dns.RcodeRefused, 2},
		{"NOTIMP", dns.RcodeNotImplemented, 2},
		{"FORMERR", dns.RcodeFormatError, 2},
		{"NXDOMAIN", dns.RcodeNameError, 1},
		{"SERVFAIL", dns.RcodeServerFailure, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)
			original := new(dns.Msg).SetRcode(query, tc.rcode)
			original.AuthenticatedData = true
			original.Answer = []dns.RR{
				&dns.AAAA{
					Hdr:  dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 300},
					AAAA: net.ParseIP("::ffff:192.0.2.1"), // IPv4-mapped, excluded
				},
				&dns.RRSIG{
					Hdr:         dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 300},
					TypeCovered: dns.TypeAAAA,
				},
			}
			before := original.String()
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
				if req.Req.Question[0].Qtype == dns.TypeAAAA {
					return &model.Response{Res: original, RType: model.ResponseTypeRESOLVED}, nil
				}

				message := new(dns.Msg).SetReply(req.Req)

				return &model.Response{Res: message, RType: model.ResponseTypeRESOLVED}, nil
			}).Times(tc.queries)
			response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), &model.Request{Req: query})
			require.NoError(t, err)
			require.Equal(t, tc.rcode, response.Res.Rcode)
			require.Empty(t, util.ExtractRecords[*dns.AAAA](response.Res))
			require.Empty(t, util.ExtractRecords[*dns.RRSIG](response.Res))
			require.False(t, response.Res.AuthenticatedData)
			require.NotSame(t, original, response.Res, "the filtered reply must not alias the upstream message")
			require.Equal(t, before, original.String(), "the upstream message must remain unchanged")
		})
	}
}
