package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestClientQueryCDEchoOnWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		hit  bool
		cd   bool
	}{
		{name: "miss CD clear"},
		{name: "miss CD set", cd: true},
		{name: "hit CD clear", hit: true},
		{name: "hit CD set", hit: true, cd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			backend := NewMockChainedResolver(t)
			backend.EXPECT().GetNext().Return(nil)
			backend.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, req *model.Request) (*model.Response, error) {
					calls++
					reply := new(dns.Msg).SetReply(req.Req)
					reply.CheckingDisabled = !req.Req.CheckingDisabled
					if tc.hit {
						reply.CheckingDisabled = false
					}
					reply.Answer = []dns.RR{&dns.A{
						Hdr: dns.RR_Header{Name: "cd.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
						A:   net.IPv4(192, 0, 2, 10),
					}}

					return &model.Response{Res: reply, RType: model.ResponseTypeRESOLVED}, nil
				},
			)
			cache, err := resolver.NewCachingResolver(t.Context(), config.Caching{}, config.DNSSEC{Validate: true})
			require.NoError(t, err)
			cache.Next(backend)
			srv := &Server{cfg: &config.Config{Upstreams: config.Upstreams{
				Timeout: config.Duration(time.Second),
			}}, queryResolver: cache}
			if tc.hit {
				seed := clientQueryWireReply(t, srv, new(dns.Msg).SetQuestion("cd.example.", dns.TypeA))
				require.False(t, seed.CheckingDisabled)
				require.Equal(t, 1, cache.EntryCount())
			}
			query := new(dns.Msg).SetQuestion("cd.example.", dns.TypeA)
			query.CheckingDisabled = tc.cd
			reply := clientQueryWireReply(t, srv, query)
			require.Equal(t, dns.RcodeSuccess, reply.Rcode)
			require.Len(t, reply.Answer, 1)
			require.Equal(t, 1, calls)
			if !tc.hit {
				require.Zero(t, cache.EntryCount(), "CD admission must precede client normalization")
			}
			require.Equal(t, tc.cd, reply.CheckingDisabled)
		})
	}
}

func TestClientQueryReturnsOnlyItsOwnECSOption(t *testing.T) {
	clientOption := &dns.EDNS0_SUBNET{
		Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24,
		Address: net.IPv4(192, 0, 2, 0).To4(),
	}
	request := new(dns.Msg).SetQuestion("ecs.example.", dns.TypeA)
	request.SetEdns0(1232, false)
	request.IsEdns0().Option = []dns.EDNS0{clientOption}
	client := newClientQuery(&model.Request{Req: request})

	response := new(dns.Msg).SetReply(request)
	response.SetEdns0(4096, false)
	util.SetEdns0Option(response, &dns.EDNS0_SUBNET{
		Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24, SourceScope: 16,
		Address: net.IPv4(192, 0, 0, 0).To4(),
	})
	client.normalizeResponse(response)
	ecs := util.GetEdns0Option[*dns.EDNS0_SUBNET](response)
	require.Equal(t, clientOption.Address, ecs.Address)
	require.Equal(t, clientOption.SourceNetmask, ecs.SourceNetmask)
	require.Equal(t, uint8(16), ecs.SourceScope)

	request = new(dns.Msg).SetQuestion("plain.example.", dns.TypeA)
	client = newClientQuery(&model.Request{Req: request})
	response = new(dns.Msg).SetReply(request)
	response.SetEdns0(1232, false)
	util.SetEdns0Option(response, clientOption)
	client.normalizeResponse(response)
	require.Nil(t, util.GetEdns0Option[*dns.EDNS0_SUBNET](response))
}

func TestResponseEcsScopeRejectsUnknownFamily(t *testing.T) {
	asked := &dns.EDNS0_SUBNET{
		Family: 3, SourceNetmask: 24, Address: net.IPv4(192, 0, 2, 0).To4(),
	}
	answered := &dns.EDNS0_SUBNET{
		Family: 3, SourceNetmask: 24, SourceScope: 16, Address: net.IPv4(192, 0, 0, 0).To4(),
	}

	require.Equal(t, asked.SourceNetmask, responseEcsScope(asked, answered))
}

func TestClientQueryCDEchoAfterRequestMutation(t *testing.T) {
	for _, mode := range []string{"success", "upstream error", "resolution error"} {
		for _, cd := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/CD=%t", mode, cd), func(t *testing.T) {
				backend := NewMockChainedResolver(t)
				backend.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
					func(_ context.Context, req *model.Request) (*model.Response, error) {
						req.Req.CheckingDisabled = !cd
						reply := new(dns.Msg).SetReply(req.Req)
						switch mode {
						case "upstream error":
							reply.Rcode = dns.RcodeServerFailure

							return &model.Response{Res: reply, RType: model.ResponseTypeRESOLVED}, nil
						case "resolution error":
							return nil, errors.New("upstream unavailable")
						default:
							return &model.Response{Res: reply, RType: model.ResponseTypeRESOLVED}, nil
						}
					},
				)
				srv := &Server{cfg: &config.Config{Upstreams: config.Upstreams{
					Timeout: config.Duration(time.Second),
				}}, queryResolver: backend}
				query := new(dns.Msg).SetQuestion("cd.example.", dns.TypeA)
				query.CheckingDisabled = cd
				reply := clientQueryWireReply(t, srv, query)
				wantCode := dns.RcodeSuccess
				if mode != "success" {
					wantCode = dns.RcodeServerFailure
				}
				require.Equal(t, wantCode, reply.Rcode)
				require.Equal(t, cd, reply.CheckingDisabled)
			})
		}
	}
}

func TestClientQueryRecursionAvailableOnWire(t *testing.T) {
	for _, mode := range []string{"success", "cached", "upstream failure", "resolution error"} {
		for _, rd := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/RD=%t", mode, rd), func(t *testing.T) {
				backend := NewMockChainedResolver(t)
				backend.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
					func(_ context.Context, req *model.Request) (*model.Response, error) {
						req.Req.RecursionDesired = !rd
						if mode == "resolution error" {
							return nil, errors.New("synthetic resolution failure")
						}
						reply := new(dns.Msg).SetReply(req.Req)
						reply.RecursionAvailable = false
						if mode == "upstream failure" {
							reply.Rcode = dns.RcodeServerFailure
						}
						responseType := model.ResponseTypeRESOLVED
						if mode == "cached" {
							responseType = model.ResponseTypeCACHED
						}

						return &model.Response{Res: reply, RType: responseType}, nil
					},
				)
				srv := &Server{cfg: &config.Config{Upstreams: config.Upstreams{
					Timeout: config.Duration(time.Second),
				}}, queryResolver: backend}
				query := new(dns.Msg).SetQuestion("recursion.example.", dns.TypeA)
				query.RecursionDesired = rd
				reply := clientQueryWireReply(t, srv, query)
				require.True(t, reply.RecursionAvailable)
				require.Equal(t, rd, reply.RecursionDesired)
				if mode == "upstream failure" || mode == "resolution error" {
					require.Equal(t, dns.RcodeServerFailure, reply.Rcode)
				}
			})
		}
	}
}

func clientQueryWireReply(t *testing.T, srv *Server, query *dns.Msg) *dns.Msg {
	t.Helper()
	raw, err := query.Pack()
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"https://example.test/dns-query", bytes.NewReader(raw))
	req.Header.Set(contentTypeHeader, dnsContentType)
	rec := httptest.NewRecorder()
	srv.dohPostRequestHandler(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	reply := new(dns.Msg)
	require.NoError(t, reply.Unpack(rec.Body.Bytes()))
	require.True(t, reply.Response)
	require.Equal(t, query.Id, reply.Id)
	require.Equal(t, query.Question, reply.Question)

	return reply
}
