package resolver

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/cache"
	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newShortTTLPolicyResolver(t *testing.T, lookup func(context.Context, *model.Request) (*model.Response, error)) *BlockingResolver {
	t.Helper()
	cfg := config.Blocking{
		BlockType: "NXDOMAIN", ClientGroupsBlock: map[string][]string{"device.example": {"restricted"}},
		Denylists: map[string][]config.BytesSource{
			"restricted": {{Type: config.BytesSourceTypeText, From: "blocked.example"}},
		},
	}
	denylist, allowlist, err := newListCaches(t.Context(), cfg, nil)
	require.NoError(t, err)
	r := &BlockingResolver{
		configurable: withConfig(&cfg), typed: withType("blocking"),
		denylistMatcher: denylist, allowlistMatcher: allowlist, blockHandler: nxDomainBlockHandler{},
		status: &status{enabled: true}, clientGroups: newClientGroupsIndex(cfg),
	}
	entries := cache.NewCacheWithOnExpired[[]net.IP](cache.Options{CleanupInterval: defaultBlockingCleanUpInterval},
		func(ctx context.Context, key string) (*[]net.IP, time.Duration) {
			r.fqdnClientIPs(ctx, key)

			return nil, 0
		})
	r.fqdnIPCache = entries
	entries.Start(t.Context())
	t.Cleanup(entries.Stop)
	upstream := &mockResolver{ResolveFn: func(ctx context.Context, req *model.Request) (*model.Response, error) {
		if req.Req.Question[0].Name == "device.example." {
			return lookup(ctx, req)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		return &model.Response{Res: new(dns.Msg).SetReply(req.Req)}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	r.Next(upstream)
	r.initFQDNIPCache(t.Context())

	return r
}

func clientAddressResponse(req *model.Request, ip net.IP, ttl uint32) *model.Response {
	msg := new(dns.Msg).SetReply(req.Req)
	if req.Req.Question[0].Qtype == dns.TypeA {
		msg.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Ttl: ttl}, A: ip}}
	}

	return &model.Response{Res: msg}
}

func TestFQDNClientShortTTLPolicyContinuity(t *testing.T) {
	for _, ttl := range []uint32{1, 2} {
		t.Run((time.Duration(ttl) * time.Second).String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newShortTTLPolicyResolver(t, func(_ context.Context, req *model.Request) (*model.Response, error) {
					return clientAddressResponse(req, net.IPv4(192, 0, 2, 10), ttl), nil
				})
				for range 32 {
					time.Sleep(time.Second / 4)
					synctest.Wait()
					reply, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
					require.NoError(t, err)
					require.Equal(t, model.ResponseTypeBLOCKED, reply.RType, "healthy short-TTL members must not lose policy between sweeps")
				}
			})
		})
	}
}

func TestFQDNClientZeroTTLPolicyUsesFreshAddresses(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		addressTTL, aliasTTL uint32
	}{
		{name: "zero address", addressTTL: 0, aliasTTL: 60},
		{name: "zero alias", addressTTL: 60, aliasTTL: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ip := net.ParseIP("192.0.2.10")
				r := newShortTTLPolicyResolver(t, func(_ context.Context, req *model.Request) (*model.Response, error) {
					msg := new(dns.Msg).SetReply(req.Req)
					if req.Req.Question[0].Qtype == dns.TypeA {
						msg.Answer = []dns.RR{
							&dns.CNAME{Hdr: dns.RR_Header{Name: "device.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: tc.aliasTTL}, Target: "target.example."},
							&dns.A{Hdr: dns.RR_Header{Name: "target.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: tc.addressTTL}, A: ip},
						}
					}

					return &model.Response{Res: msg}, nil
				})
				for _, client := range []string{"192.0.2.10", "192.0.2.20"} {
					ip = net.ParseIP(client)
					reply, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, client))
					require.NoError(t, err)
					require.Equal(t, model.ResponseTypeBLOCKED, reply.RType, "a fresh zero-TTL lookup must apply to this request without reusing the previous address")
				}
				reply, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
				require.NoError(t, err)
				require.Equal(t, model.ResponseTypeRESOLVED, reply.RType, "the previous zero-TTL address must not survive in the client cache")
			})
		})
	}
}

func TestFQDNClientRefreshSharedAndCancelable(t *testing.T) {
	for _, ttl := range []uint32{0, 1} {
		t.Run((time.Duration(ttl) * time.Second).String(), func(t *testing.T) {
			testFQDNClientRefreshSharedAndCancelable(t, ttl)
		})
	}
}

func testFQDNClientRefreshSharedAndCancelable(t *testing.T, ttl uint32) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		r := newShortTTLPolicyResolver(t, func(ctx context.Context, req *model.Request) (*model.Response, error) {
			if req.Req.Question[0].Qtype == dns.TypeA && calls.Add(1) > 1 {
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			return clientAddressResponse(req, net.IPv4(192, 0, 2, 10), ttl), nil
		})
		time.Sleep(time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() {
			_, err := r.Resolve(ctx, newRequestWithClient("blocked.example.", A, "192.0.2.10"))
			canceled <- err
		}()
		synctest.Wait()
		const clients = 16
		results := make(chan *model.Response, clients)
		errors := make(chan error, clients)
		var wg sync.WaitGroup
		for range clients {
			wg.Go(func() {
				reply, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
				results <- reply
				errors <- err
			})
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.ErrorIs(t, <-canceled, context.Canceled)
		require.Empty(t, results, "healthy waiters must wait for fresh addresses")
		close(release)
		wg.Wait()
		for range clients {
			require.NoError(t, <-errors)
			require.Equal(t, model.ResponseTypeBLOCKED, (<-results).RType)
		}
		require.Equal(t, int32(2), calls.Load(), "concurrent requests must share one address refresh")
	})
}

func TestFQDNClientExpiredAddressesRecoverAfterRefreshFailure(t *testing.T) {
	for _, failure := range []string{"upstream error", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var unhealthy atomic.Bool
				var lookups atomic.Int32
				r := newShortTTLPolicyResolver(t, func(ctx context.Context, req *model.Request) (*model.Response, error) {
					lookups.Add(1)
					if unhealthy.Load() {
						if failure == "timeout" {
							if _, ok := ctx.Deadline(); !ok {
								return nil, errors.New("refresh has no deadline")
							}
							<-ctx.Done()

							return nil, ctx.Err()
						}

						return nil, errors.New("temporary address lookup failure")
					}

					return clientAddressResponse(req, net.IPv4(192, 0, 2, 10), 1), nil
				})
				unhealthy.Store(true)
				time.Sleep(time.Second)
				started := time.Now()
				reply, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
				require.NoError(t, err)
				require.Equal(t, model.ResponseTypeRESOLVED, reply.RType, "expired membership must not be extended after a failed refresh")
				if failure == "timeout" {
					require.Equal(t, defaultBlockingCleanUpInterval, time.Since(started), "the shared A/AAAA refresh must have one finite deadline")
				}
				unhealthy.Store(false)
				failedLookups := lookups.Load()
				started = time.Now()
				reply, err = r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
				require.NoError(t, err)
				require.Equal(t, model.ResponseTypeRESOLVED, reply.RType, "failed refreshes must retain the bounded empty-result retry interval")
				require.Equal(t, failedLookups, lookups.Load(), "a live empty result must not retry before its deadline")
				require.Zero(t, time.Since(started))
				time.Sleep(defaultBlockingCleanUpInterval)
				reply, err = r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
				require.NoError(t, err)
				require.Equal(t, model.ResponseTypeBLOCKED, reply.RType, "a healthy request must recover after the retry interval")
				require.Equal(t, failedLookups+2, lookups.Load())
			})
		})
	}
}

func TestFQDNClientRefreshRemovesOldAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ip := net.IPv4(192, 0, 2, 10)
		r := newShortTTLPolicyResolver(t, func(_ context.Context, req *model.Request) (*model.Response, error) {
			return clientAddressResponse(req, ip, 1), nil
		})
		ip = net.IPv4(192, 0, 2, 20)
		time.Sleep(time.Second)
		reply, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.20"))
		require.NoError(t, err)
		require.Equal(t, model.ResponseTypeBLOCKED, reply.RType)
		reply, err = r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
		require.NoError(t, err)
		require.Equal(t, model.ResponseTypeRESOLVED, reply.RType)
	})
}

func TestFQDNClientLookupDoesNotExtendEarlierAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &BlockingResolver{typed: withType("blocking")}
		upstream := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
			if req.Req.Question[0].Qtype == dns.TypeAAAA {
				time.Sleep(2 * time.Second)
			}

			return clientAddressResponse(req, net.IPv4(192, 0, 2, 10), 1), nil
		}}
		upstream.On("Resolve", mock.Anything).Return(nil, nil)
		r.Next(upstream)
		ips, _ := r.queryForFQIdentifierIPs(t.Context(), "device.example")
		require.Empty(t, *ips, "a slow second-family lookup must not renew an already expired first-family answer")
	})
}

func TestFQDNClientEmptyResultBackoff(t *testing.T) {
	for _, failure := range []string{"name error", "empty answer", "upstream error", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var lookups atomic.Int32
				r := newShortTTLPolicyResolver(t, func(ctx context.Context, req *model.Request) (*model.Response, error) {
					lookups.Add(1)
					if failure == "timeout" {
						<-ctx.Done()

						return nil, ctx.Err()
					}
					time.Sleep(100 * time.Millisecond)
					if failure == "upstream error" {
						return nil, errors.New("temporary address lookup failure")
					}
					msg := new(dns.Msg).SetReply(req.Req)
					if failure == "name error" {
						msg.Rcode = dns.RcodeNameError
					}

					return &model.Response{Res: msg}, nil
				})
				started := time.Now()
				for range 3 {
					reply, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
					require.NoError(t, err)
					require.Equal(t, model.ResponseTypeRESOLVED, reply.RType)
				}
				require.Equal(t, int32(2), lookups.Load(), "a live empty result must prevent per-query address retries")
				require.Zero(t, time.Since(started), "business queries must not wait for another empty lookup before its retry deadline")
			})
		})
	}
}

func TestFQDNClientPreservesFreshAAfterAAAATimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  uint32
		want model.ResponseType
	}{
		{name: "fresh IPv4", ttl: 60, want: model.ResponseTypeBLOCKED},
		{name: "expired IPv4", ttl: 1, want: model.ResponseTypeRESOLVED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var successfulA atomic.Int32
				r := newShortTTLPolicyResolver(t, func(ctx context.Context, req *model.Request) (*model.Response, error) {
					if req.Req.Question[0].Qtype == dns.TypeAAAA {
						<-ctx.Done()

						return nil, ctx.Err()
					}
					successfulA.Add(1)

					return clientAddressResponse(req, net.IPv4(192, 0, 2, 10), tc.ttl), nil
				})
				started := time.Now()
				reply, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "192.0.2.10"))
				require.NoError(t, err)
				require.Equal(t, tc.want, reply.RType, "another address family's timeout must not discard a fresh address or revive an expired one")
				require.Equal(t, int32(1), successfulA.Load())
				require.Zero(t, time.Since(started), "the completed refresh must be reusable")
			})
		})
	}
}

func TestFQDNClientRefreshSkipsLiteralAddressPolicies(t *testing.T) {
	for _, tc := range []struct {
		name, identifier, clientIP string
	}{
		{name: "IPv4", identifier: "192.0.2.10", clientIP: "192.0.2.10"},
		{name: "IPv4 network", identifier: "192.0.2.0/24", clientIP: "192.0.2.10"},
		{name: "mapped IPv4", identifier: "::ffff:192.0.2.10", clientIP: "192.0.2.10"},
		{name: "IPv6", identifier: "2001:db8::10", clientIP: "2001:db8::10"},
		{name: "IPv6 network", identifier: "2001:db8::/64", clientIP: "2001:db8::10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &BlockingResolver{
				typed: withType("blocking"), fqdnIPCache: cache.NewCache[[]net.IP](cache.Options{}),
				clientGroups: newClientGroupsIndex(config.Blocking{ClientGroupsBlock: map[string][]string{tc.identifier: {"restricted"}}}),
			}
			calls := 0
			upstream := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
				calls++

				return &model.Response{Res: new(dns.Msg).SetReply(req.Req)}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			r.Next(upstream)
			groups := r.collectGroupsForClient(t.Context(), &model.Request{ClientIP: net.ParseIP(tc.clientIP)})
			require.Equal(t, []scheduledGroup{{group: "restricted"}}, groups)
			require.Zero(t, calls, "literal address policies must not wait for DNS refreshes")
		})
	}
}

func TestFQDNClientAddressLifetime(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		aTTL, aaaaTTL, aliasTTL uint32
		failAAAA                bool
		aaaaDelay               time.Duration
		wantTTL                 time.Duration
		wantIPs                 int
	}{
		{name: "short IPv4", aTTL: 1, aaaaTTL: 3600, aliasTTL: 3600, wantTTL: time.Second, wantIPs: 2},
		{name: "short IPv6", aTTL: 3600, aaaaTTL: 1, aliasTTL: 3600, wantTTL: time.Second, wantIPs: 2},
		{name: "short alias", aTTL: 3600, aaaaTTL: 3600, aliasTTL: 2, wantTTL: 2 * time.Second, wantIPs: 2},
		{name: "zero address", aTTL: 0, aaaaTTL: 3600, aliasTTL: 3600, wantIPs: 2},
		{name: "zero IPv6", aTTL: 3600, aaaaTTL: 0, aliasTTL: 3600, wantIPs: 2},
		{name: "zero alias", aTTL: 3600, aaaaTTL: 3600, aliasTTL: 0, wantIPs: 2},
		{name: "expired IPv4 with fresh IPv6", aTTL: 1, aaaaTTL: 60, aliasTTL: 60, aaaaDelay: 2 * time.Second, wantTTL: time.Minute, wantIPs: 1},
		{name: "expired alias with fresh IPv6", aTTL: 60, aaaaTTL: 60, aliasTTL: 1, aaaaDelay: 2 * time.Second, wantTTL: time.Minute, wantIPs: 1},
		{name: "zero alias does not revive expired IPv4", aTTL: 1, aaaaTTL: 60, aliasTTL: 0, aaaaDelay: 2 * time.Second, wantTTL: time.Minute, wantIPs: 1},
		{name: "failed IPv6", aTTL: 3600, aliasTTL: 3600, failAAAA: true, wantTTL: defaultBlockingCleanUpInterval, wantIPs: 1},
		{name: "short IPv4 with failed IPv6", aTTL: 1, aliasTTL: 3600, failAAAA: true, wantTTL: time.Second, wantIPs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &BlockingResolver{typed: withType("blocking")}
				upstream := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
					msg := new(dns.Msg).SetReply(req.Req)
					if req.Req.Question[0].Qtype == dns.TypeA {
						msg.Answer = []dns.RR{
							&dns.CNAME{Hdr: dns.RR_Header{Ttl: tc.aliasTTL}, Target: "target.example."},
							&dns.A{Hdr: dns.RR_Header{Ttl: tc.aTTL}, A: net.IPv4(192, 0, 2, 10)},
						}
					} else {
						time.Sleep(tc.aaaaDelay)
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
		})
	}
}
