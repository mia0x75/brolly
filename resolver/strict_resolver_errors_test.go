package resolver

import (
	"context"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestStrictResolverPreservesUpstreamErrors(t *testing.T) {
	request := newRequest("host.example.", dns.Type(dns.TypeA))
	message := new(dns.Msg).SetRcode(request.Req, dns.RcodeServerFailure)
	message.SetEdns0(1232, false)
	message.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_EDE{
		InfoCode: dns.ExtendedErrorCodeNoReachableAuthority, ExtraText: "mock upstream failure",
	}}
	failure := &UpstreamServerError{Msg: message}
	upstreams := make([]Resolver, 0, 2)
	for _, err := range []error{failure, context.DeadlineExceeded} {
		upstream := &mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
			return nil, err
		}}
		upstream.On("Resolve", mock.Anything).Return(nil, nil)
		upstreams = append(upstreams, upstream)
	}
	response, err := newStrictResolver(config.UpstreamGroup{}, upstreams).Resolve(t.Context(), request)
	require.Nil(t, response)
	var actual *UpstreamServerError
	require.ErrorAs(t, err, &actual)
	require.Same(t, failure, actual)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, "mock upstream failure", actual.Msg.IsEdns0().Option[0].(*dns.EDNS0_EDE).ExtraText)
}

func TestStrictResolverReturnsSuccessfulFallback(t *testing.T) {
	request := newRequest("host.example.", dns.Type(dns.TypeA))
	want := &model.Response{Res: new(dns.Msg).SetReply(request.Req)}
	failed := &mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
		return nil, context.DeadlineExceeded
	}}
	healthy := &mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
		return want, nil
	}}
	for _, upstream := range []*mockResolver{failed, healthy} {
		upstream.On("Resolve", mock.Anything).Return(nil, nil)
	}
	response, err := newStrictResolver(config.UpstreamGroup{}, []Resolver{failed, healthy}).Resolve(t.Context(), request)
	require.NoError(t, err)
	require.Same(t, want, response)
}

func TestStrictResolverEmptyGroupFails(t *testing.T) {
	response, err := newStrictResolver(config.UpstreamGroup{}, nil).Resolve(t.Context(),
		newRequest("host.example.", dns.Type(dns.TypeA)))
	require.Nil(t, response)
	require.ErrorContains(t, err, "no resolver returned an answer")
}
