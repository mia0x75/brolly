package resolver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDNS64PreservesAErrorReplies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		rcode int
		rtype model.ResponseType
	}{
		{"REFUSED", dns.RcodeRefused, model.ResponseTypeRESOLVED},
		{"cached REFUSED", dns.RcodeRefused, model.ResponseTypeCACHED},
		{"blocked REFUSED", dns.RcodeRefused, model.ResponseTypeBLOCKED},
		{"FORMERR", dns.RcodeFormatError, model.ResponseTypeRESOLVED},
		{"NOTIMP", dns.RcodeNotImplemented, model.ResponseTypeRESOLVED},
		{"SERVFAIL", dns.RcodeServerFailure, model.ResponseTypeRESOLVED},
		{"NXDOMAIN", dns.RcodeNameError, model.ResponseTypeRESOLVED},
		{"BOGUS", dns.RcodeServerFailure, model.ResponseTypeBOGUS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)
			query.Id = 1234
			aQuery := query.Copy()
			aQuery.Id = 5678
			aQuery.Question[0].Qtype = dns.TypeA
			failure := new(dns.Msg).SetRcode(aQuery, tc.rcode)
			failure.RecursionAvailable = true
			failure.Answer = []dns.RR{&dns.CNAME{
				Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 60}, Target: "target.example.",
			}}
			failure.Ns = []dns.RR{&dns.SOA{
				Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60},
				Ns:  "ns.example.", Mbox: "hostmaster.example.", Minttl: 60,
			}}
			failure.SetEdns0(1232, false)
			util.SetEdns0Option(failure, &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeOther, ExtraText: "MOCK_FAILURE"})
			before := failure.Copy()
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
				if req.Req.Question[0].Qtype == dns.TypeAAAA {
					message := new(dns.Msg).SetReply(req.Req)
					message.Ns = []dns.RR{dns.Copy(failure.Ns[0])}

					return &model.Response{Res: message}, nil
				}

				return &model.Response{Res: failure, RType: tc.rtype, Reason: "MOCK_FAILURE", ReasonLabel: "upstream failure"}, nil
			}).Twice()
			response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), &model.Request{Req: query})
			require.NoError(t, err)
			require.Equal(t, tc.rcode, response.Res.Rcode, "an A error must not become successful AAAA NODATA")
			require.Equal(t, query.Id, response.Res.Id)
			require.Equal(t, query.Question, response.Res.Question)
			require.Equal(t, tc.rtype, response.RType)
			require.Equal(t, "MOCK_FAILURE", response.Reason)
			require.Equal(t, "upstream failure", response.ReasonLabel)
			require.True(t, response.Res.RecursionAvailable)
			require.Equal(t, before.Answer, response.Res.Answer)
			require.Equal(t, before.Ns, response.Res.Ns)
			require.Equal(t, before.Extra, response.Res.Extra)
			require.Empty(t, util.ExtractRecords[*dns.AAAA](response.Res))
			response.Res.Question[0].Name = "changed.example."
			response.Res.Answer[0].Header().Ttl = 0
			util.GetEdns0Option[*dns.EDNS0_EDE](response.Res).ExtraText = "changed"
			require.Equal(t, before, failure, "upstream and cache messages must remain private")
			require.Equal(t, "host.example.", query.Question[0].Name)
		})
	}
}

func TestDNS64PropagatesAErrors(t *testing.T) {
	t.Parallel()
	query := new(dns.Msg).SetQuestion("host.example.", dns.TypeA)
	query.Id = 1234
	failure := new(dns.Msg).SetRcode(query, dns.RcodeServerFailure)
	failure.SetEdns0(1232, false)
	util.SetEdns0Option(failure, &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeNetworkError, ExtraText: "MOCK_FAILURE"})
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"transport", errors.New("mock transport failure")},
		{"validation", errors.New("mock validation failure")},
		{"cancellation", context.Canceled},
		{"deadline", context.DeadlineExceeded},
		{"typed SERVFAIL", fmt.Errorf("mock upstream: %w", &UpstreamServerError{Msg: failure})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := failure.String()
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
				if req.Req.Question[0].Qtype == dns.TypeA {
					return nil, tc.err
				}
				message := new(dns.Msg).SetReply(req.Req)
				message.Ns = []dns.RR{&dns.SOA{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60}, Minttl: 60}}

				return &model.Response{Res: message}, nil
			}).Twice()
			request := &model.Request{Req: new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)}
			request.Req.Id = 5678
			response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), request)
			require.ErrorIs(t, err, tc.err)
			require.Nil(t, response, "an A failure must not return successful AAAA NODATA")
			if typed, ok := errors.AsType[*UpstreamServerError](tc.err); ok {
				got, found := errors.AsType[*UpstreamServerError](err)
				require.True(t, found)
				require.Same(t, typed, got, "the server needs the typed error and EDE to assemble the AAAA failure")
			}
			require.Equal(t, before, failure.String())
		})
	}
}

func TestDNS64NeverSynthesizesRefusedARecords(t *testing.T) {
	t.Parallel()
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
		message := new(dns.Msg).SetReply(req.Req)
		if req.Req.Question[0].Qtype == dns.TypeA {
			message.Rcode = dns.RcodeRefused
			message.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 1)}}
		}

		return &model.Response{Res: message}, nil
	}).Twice()
	request := &model.Request{Req: new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)}
	response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeRefused, response.Res.Rcode)
	require.Len(t, util.ExtractRecords[*dns.A](response.Res), 1)
	require.Empty(t, util.ExtractRecords[*dns.AAAA](response.Res))
}

func TestDNS64StopsSynthesisAfterACancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
		message := new(dns.Msg).SetReply(req.Req)
		if req.Req.Question[0].Qtype == dns.TypeA {
			cancel()
			message.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 1)}}
		}

		return &model.Response{Res: message}, nil
	}).Twice()
	response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(ctx,
		&model.Request{Req: new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, response)
}
