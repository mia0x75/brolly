package resolver

import (
	"context"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestUpstreamGroupsPreferAnswersToFailureReplies(t *testing.T) {
	for _, strategy := range []config.UpstreamStrategy{
		config.UpstreamStrategyStrict, config.UpstreamStrategyParallelBest, config.UpstreamStrategyRandom,
	} {
		for _, rcode := range []int{dns.RcodeServerFailure, dns.RcodeRefused, dns.RcodeFormatError} {
			t.Run(strategy.String()+"/"+dns.RcodeToString[rcode], func(t *testing.T) {
				query := newRequest("host.example.", dns.Type(dns.TypeA))
				answer := &model.Response{Res: new(dns.Msg).SetReply(query.Req)}
				failure := &model.Response{Res: new(dns.Msg).SetRcode(query.Req, rcode)}
				upstreams := make([]Resolver, 0, 2)
				for _, response := range []*model.Response{failure, answer} {
					upstream := &mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
						return response, nil
					}}
					upstream.On("Resolve", mock.Anything).Return(nil, nil)
					upstreams = append(upstreams, upstream)
				}
				cfg := config.UpstreamGroup{Strategy: strategy}
				var group Resolver = newParallelBestResolver(cfg, upstreams)
				if strategy == config.UpstreamStrategyStrict {
					group = newStrictResolver(cfg, upstreams)
				}
				response, err := group.Resolve(t.Context(), query)
				require.NoError(t, err)
				require.Same(t, answer, response)
			})
		}
	}
}

func TestUpstreamGroupsPreserveCancellationAfterFailureReply(t *testing.T) {
	for _, tc := range []struct {
		strategy config.UpstreamStrategy
		stop     string
	}{
		{config.UpstreamStrategyStrict, "cancel"},
		{config.UpstreamStrategyStrict, "deadline"},
		{config.UpstreamStrategyStrict, "upstream timeout"},
		{config.UpstreamStrategyParallelBest, "cancel"},
		{config.UpstreamStrategyParallelBest, "deadline"},
		{config.UpstreamStrategyParallelBest, "upstream timeout"},
		{config.UpstreamStrategyRandom, "cancel"},
		{config.UpstreamStrategyRandom, "deadline"},
		{config.UpstreamStrategyRandom, "upstream timeout"},
	} {
		t.Run(tc.strategy.String()+"/"+tc.stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				var calls atomic.Int32
				upstreams := make([]Resolver, 0, 2)
				for range 2 {
					upstream := &mockResolver{ResolveFn: func(ctx context.Context, request *model.Request) (*model.Response, error) {
						if calls.Add(1) == 1 {
							return &model.Response{Res: new(dns.Msg).SetRcode(request.Req, dns.RcodeRefused)}, nil
						}
						if tc.stop == "upstream timeout" {
							return nil, context.DeadlineExceeded
						}
						<-ctx.Done()

						return nil, ctx.Err()
					}}
					upstream.On("Resolve", mock.Anything).Return(nil, nil)
					upstreams = append(upstreams, upstream)
				}
				cfg := config.UpstreamGroup{Strategy: tc.strategy}
				var group Resolver = newParallelBestResolver(cfg, upstreams)
				if tc.strategy == config.UpstreamStrategyStrict {
					group = newStrictResolver(cfg, upstreams)
				}
				validation, err := NewDNSSECResolver(t.Context(), config.DNSSEC{Validate: true}, group)
				require.NoError(t, err)
				validation.Next(group)
				done := make(chan struct{})
				var response *model.Response
				go func() {
					defer close(done)
					response, err = validation.Resolve(ctx, newRequest("host.example.", dns.Type(dns.TypeA)))
				}()
				synctest.Wait()
				if tc.stop == "cancel" {
					cancel()
				}
				<-done
				if tc.stop == "upstream timeout" {
					require.NoError(t, err)
					require.NotNil(t, response)
					require.Equal(t, dns.RcodeRefused, response.Res.Rcode)

					return
				}
				require.ErrorIs(t, err, ctx.Err())
				require.Nil(t, response)
			})
		})
	}
}

func TestUpstreamGroupsSkipAttemptsAfterCancellation(t *testing.T) {
	for _, strategy := range []config.UpstreamStrategy{config.UpstreamStrategyStrict, config.UpstreamStrategyRandom} {
		for _, phase := range []string{"before query", "after failure reply"} {
			t.Run(strategy.String()+"/"+phase, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if phase == "before query" {
					cancel()
				}
				var calls atomic.Int32
				upstreams := make([]Resolver, 0, 2)
				for range 2 {
					upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
						calls.Add(1)
						cancel()

						return &model.Response{Res: new(dns.Msg).SetRcode(request.Req, dns.RcodeRefused)}, nil
					}}
					upstream.On("Resolve", mock.Anything).Return(nil, nil)
					upstreams = append(upstreams, upstream)
				}
				cfg := config.UpstreamGroup{Strategy: strategy}
				var group Resolver = newParallelBestResolver(cfg, upstreams)
				if strategy == config.UpstreamStrategyStrict {
					group = newStrictResolver(cfg, upstreams)
				}
				response, err := group.Resolve(ctx, newRequest("host.example.", dns.Type(dns.TypeA)))
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, response)
				wantCalls := int32(1)
				if phase == "before query" {
					wantCalls = 0
				}
				require.Equal(t, wantCalls, calls.Load())
			})
		}
	}
}

func TestCustomCNAMEFailureKeepsTargetReasonWithoutAliasAnswers(t *testing.T) {
	alias, err := dns.NewRR("alias.example. 60 IN CNAME target.example.")
	require.NoError(t, err)
	custom := NewCustomDNSResolver(config.CustomDNS{Mapping: config.CustomDNSMapping{"alias.example": {alias}}})
	upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
		message := new(dns.Msg).SetRcode(request.Req, dns.RcodeRefused)
		util.SetEdns0Option(message, &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeBlocked, ExtraText: "MOCK_BLOCK"})

		return &model.Response{
			Res: message, RType: model.ResponseTypeBLOCKED, Reason: "MOCK_BLOCK", ReasonLabel: "MOCK_GROUP",
		}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	custom.Next(upstream)
	query := newRequest("alias.example.", dns.Type(dns.TypeA))
	response, err := custom.Resolve(t.Context(), query)
	require.NoError(t, err)
	require.Equal(t, dns.RcodeRefused, response.Res.Rcode)
	require.Empty(t, response.Res.Answer)
	require.Equal(t, query.Req.Question, response.Res.Question)
	require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
	require.Equal(t, "MOCK_BLOCK", response.Reason)
	require.Equal(t, "MOCK_GROUP", response.ReasonLabel)
	require.Equal(t, "MOCK_BLOCK", util.GetEdns0Option[*dns.EDNS0_EDE](response.Res).ExtraText)
}

func TestUpstreamFailureSelectionUsesConfigurationOrder(t *testing.T) {
	configured := benchUpstreamStatuses(2)
	query := newRequest("host.example.", dns.Type(dns.TypeA))
	first := &model.Response{Res: new(dns.Msg).SetRcode(query.Req, dns.RcodeRefused)}
	second := &model.Response{Res: new(dns.Msg).SetRcode(query.Req, dns.RcodeServerFailure)}
	for _, reverse := range []bool{false, true} {
		results := []requestResponse{{upstream: configured[0], response: first}, {upstream: configured[1], response: second}}
		if reverse {
			results[0], results[1] = results[1], results[0]
		}
		ch := make(chan requestResponse, len(results))
		for _, result := range results {
			ch <- result
		}
		answer, failure, errs := evaluateResponses(t.Context(), slog.New(slog.DiscardHandler), ch, configured, len(results))
		require.Nil(t, answer)
		require.Empty(t, errs)
		require.Same(t, first, failure.response)
	}
}

func TestBootstrapFailureLeavesOtherAddressFamilyUsable(t *testing.T) {
	upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
		reply := new(dns.Msg).SetRcode(request.Req, dns.RcodeRefused)
		if request.Req.Question[0].Qtype == dns.TypeA {
			reply.Rcode = dns.RcodeSuccess
			reply.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET},
				A:   net.IPv4(192, 0, 2, 1),
			}}
		}

		return &model.Response{Res: reply}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	bootstrap := &Bootstrap{resolver: upstream}
	ips, err := bootstrap.resolve(t.Context(), "host.example.", []dns.Type{dns.Type(dns.TypeA), dns.Type(dns.TypeAAAA)})
	require.NoError(t, err)
	require.Len(t, ips, 1)
	require.True(t, ips[0].Equal(net.IPv4(192, 0, 2, 1)))
	_, err = bootstrap.resolve(t.Context(), "host.example.", []dns.Type{dns.Type(dns.TypeAAAA)})
	require.ErrorIs(t, err, errFailureReply)
}

func TestDNSSECDoesNotValidateUpstreamFailureReplies(t *testing.T) {
	for _, rcode := range []int{dns.RcodeServerFailure, dns.RcodeRefused, dns.RcodeNotImplemented, dns.RcodeFormatError} {
		t.Run(util.RcodeName(rcode), func(t *testing.T) {
			calls := 0
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, request *model.Request) (*model.Response, error) {
				calls++
				require.Equal(t, dns.TypeA, request.Req.Question[0].Qtype)
				message := new(dns.Msg).SetRcode(request.Req, rcode)
				util.SetEdns0Option(message, &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeNetworkError})

				return &model.Response{Res: message}, nil
			}).Twice()
			validation, err := NewDNSSECResolver(t.Context(), config.DNSSEC{Validate: true}, upstream)
			require.NoError(t, err)
			validation.Next(upstream)
			for range 2 {
				response, err := validation.Resolve(t.Context(), newRequest("host.example.", dns.Type(dns.TypeA)))
				require.NoError(t, err)
				require.Equal(t, rcode, response.Res.Rcode)
				require.Equal(t, dns.ExtendedErrorCodeNetworkError, util.GetEdns0Option[*dns.EDNS0_EDE](response.Res).InfoCode)
			}
			require.Equal(t, 2, calls)
		})
	}
}
