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

func TestDNS64SynthesizesAfterAAAAError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		rcode int
	}{
		{"REFUSED", dns.RcodeRefused},
		{"FORMERR", dns.RcodeFormatError},
		{"NOTIMP", dns.RcodeNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)
			query.SetEdns0(1232, true)
			initial := new(dns.Msg).SetRcode(query, tc.rcode)
			initial.Answer = []dns.RR{&dns.AAAA{
				Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 60}, AAAA: net.ParseIP("2001:db8::1"),
			}}
			before := initial.String()
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
				if req.Req.Question[0].Qtype == dns.TypeAAAA {
					return &model.Response{Res: initial, RType: model.ResponseTypeRESOLVED}, nil
				}
				require.Equal(t, dns.TypeA, req.Req.Question[0].Qtype)
				require.Equal(t, query.Id, req.Req.Id)
				require.True(t, req.Req.IsEdns0().Do())
				message := new(dns.Msg).SetReply(req.Req)
				message.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 1)}}

				return &model.Response{Res: message, RType: model.ResponseTypeRESOLVED}, nil
			}).Twice()
			response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), &model.Request{Req: query})
			require.NoError(t, err)
			require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
			require.Equal(t, model.ResponseTypeSYNTHESIZED, response.RType)
			require.Equal(t, "DNS64", response.Reason)
			require.Equal(t, query.Id, response.Res.Id)
			require.Equal(t, query.Question, response.Res.Question)
			require.False(t, response.Res.AuthenticatedData)
			records := util.ExtractRecords[*dns.AAAA](response.Res)
			require.Len(t, records, 1)
			require.Equal(t, "64:ff9b::c000:201", records[0].AAAA.String())
			require.Equal(t, before, initial.String())
			require.Equal(t, dns.TypeAAAA, query.Question[0].Qtype)
		})
	}
}

func TestDNS64PreservesInitialTerminalReplies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rcode     int
		rtype     model.ResponseType
		truncated bool
	}{
		{"NXDOMAIN", dns.RcodeNameError, model.ResponseTypeRESOLVED, false},
		{"upstream SERVFAIL", dns.RcodeServerFailure, model.ResponseTypeRESOLVED, false},
		{"blocked refusal", dns.RcodeRefused, model.ResponseTypeBLOCKED, false},
		{"blocked sink", dns.RcodeSuccess, model.ResponseTypeBLOCKED, false},
		{"validation failure", dns.RcodeServerFailure, model.ResponseTypeBOGUS, false},
		{"BOGUS label", dns.RcodeSuccess, model.ResponseTypeBOGUS, false},
		{"truncated refusal", dns.RcodeRefused, model.ResponseTypeRESOLVED, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)
			initial := new(dns.Msg).SetRcode(query, tc.rcode)
			initial.Truncated = tc.truncated
			initial.SetEdns0(1232, false)
			util.SetEdns0Option(initial, &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeDNSBogus, ExtraText: "MOCK_FAILURE"})
			want := &model.Response{Res: initial, RType: tc.rtype, Reason: "MOCK_FAILURE", ReasonLabel: "terminal reply"}
			before := initial.String()
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).Return(want, nil).Once()
			response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), &model.Request{Req: query})
			require.NoError(t, err)
			require.Same(t, want, response, "a terminal reply must not reach the A lookup")
			require.Equal(t, before, initial.String())
		})
	}
}

func TestDNS64PreservesInitialErrors(t *testing.T) {
	t.Parallel()
	query := new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)
	failure := new(dns.Msg).SetRcode(query, dns.RcodeServerFailure)
	failure.SetEdns0(1232, false)
	util.SetEdns0Option(failure, &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeNetworkError, ExtraText: "MOCK_FAILURE"})
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"transport", errors.New("mock transport failure")},
		{"opaque validation", errors.New("mock validation failure")},
		{"cancellation", fmt.Errorf("mock resolver: %w", context.Canceled)},
		{"deadline", fmt.Errorf("mock resolver: %w", context.DeadlineExceeded)},
		{"typed SERVFAIL before validation", fmt.Errorf("mock upstream: %w", &UpstreamServerError{Msg: failure})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := failure.String()
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).Return(nil, tc.err).Once()
			validation, err := NewDNSSECResolver(t.Context(), config.DNSSEC{Validate: true}, upstream)
			require.NoError(t, err)
			chain := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), validation, upstream)
			response, err := chain.Resolve(t.Context(), &model.Request{Req: query.Copy()})
			require.ErrorIs(t, err, tc.err)
			require.Nil(t, response)
			require.Equal(t, before, failure.String())
		})
	}
}

func TestDNS64DoesNotFallbackAfterCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
		cancel()

		return &model.Response{Res: new(dns.Msg).SetRcode(req.Req, dns.RcodeRefused)}, nil
	}).Once()
	response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(ctx,
		&model.Request{Req: new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, response)
}

func TestDNS64ClientValidationKeepsInitialError(t *testing.T) {
	t.Parallel()
	query := new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)
	query.CheckingDisabled = true
	query.SetEdns0(1232, true)
	before := query.String()
	want := &model.Response{Res: new(dns.Msg).SetRcode(query, dns.RcodeRefused), RType: model.ResponseTypeRESOLVED}
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).Return(want, nil).Once()
	response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), &model.Request{Req: query})
	require.NoError(t, err)
	require.Same(t, want, response)
	require.Equal(t, before, query.String())
}

func TestDNS64KeepsDNSSECValidationFailureTerminal(t *testing.T) {
	t.Parallel()
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
		require.NotEqual(t, dns.TypeA, req.Req.Question[0].Qtype, "an unvalidated AAAA denial must not trigger synthesis")
		message := new(dns.Msg).SetReply(req.Req)
		if req.Req.Question[0].Qtype == dns.TypeAAAA {
			message.Rcode = dns.RcodeRefused
		}

		return &model.Response{Res: message, RType: model.ResponseTypeRESOLVED}, nil
	})
	validation, err := NewDNSSECResolver(t.Context(), config.DNSSEC{Validate: true}, upstream)
	require.NoError(t, err)
	chain := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), validation, upstream)
	response, err := chain.Resolve(t.Context(), &model.Request{Req: new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)})
	require.NoError(t, err)
	require.Equal(t, dns.RcodeServerFailure, response.Res.Rcode)
	require.Equal(t, model.ResponseTypeBOGUS, response.RType)
	require.NotNil(t, util.GetEdns0Option[*dns.EDNS0_EDE](response.Res))
}
