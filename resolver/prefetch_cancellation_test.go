package resolver

import (
	"context"
	"net"
	"sync"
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

func TestCachingResolverCancelledExpiredMissReturnsContextError(t *testing.T) {
	r, err := NewCachingResolver(t.Context(), config.Caching{
		Prefetching: true, PrefetchExpires: config.Duration(time.Minute),
	}, config.DNSSEC{})
	require.NoError(t, err)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	var calls atomic.Int32
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().GetNext().Return(nil)
	upstream.EXPECT().Type().Return("test upstream").Maybe()
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, req *model.Request) (*model.Response, error) {
		if calls.Add(1) > 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		message := new(dns.Msg).SetReply(req.Req)
		message.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "cancel.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 1)}}

		return &model.Response{Res: message, RType: model.ResponseTypeRESOLVED}, nil
	}).Twice()
	chain := Chain(r, upstream)
	first, err := chain.Resolve(t.Context(), newRequest("cancel.example.", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	packed, err := first.Res.Pack()
	require.NoError(t, err)
	r.resultCache.Put(util.GenerateCacheKey(dns.Type(dns.TypeA), "cancel.example"), &cachedAnswer{wire: packed}, time.Nanosecond)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, resolveErr := chain.Resolve(ctx, newRequest("cancel.example.", dns.Type(dns.TypeA)))
		done <- resolveErr
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("expired miss did not start")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelled request waited for the upstream")
	}
	once.Do(func() { close(release) })
}

func TestPrefetchMissUsesOneResolution(t *testing.T) {
	for _, fail := range []bool{false, true} {
		r, err := NewCachingResolver(t.Context(), config.Caching{
			Prefetching: true, PrefetchThreshold: 5, PrefetchExpires: config.Duration(time.Hour),
		}, config.DNSSEC{})
		require.NoError(t, err)
		var calls atomic.Int32
		r.Next(cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
			if calls.Add(1) > 10 {
				return cacheMissAnswer(req), nil
			}
			if fail {
				return nil, context.DeadlineExceeded
			}

			return &model.Response{Res: new(dns.Msg).SetRcode(req.Req, dns.RcodeServerFailure)}, nil
		}})
		for range 10 {
			resp, resolveErr := r.Resolve(t.Context(), newRequest("hot.example.", dns.Type(dns.TypeA)))
			if fail {
				require.ErrorIs(t, resolveErr, context.DeadlineExceeded)
			} else {
				require.NoError(t, resolveErr)
				require.Equal(t, dns.RcodeServerFailure, resp.Res.Rcode)
			}
		}
		require.EqualValues(t, 10, calls.Load())
		for _, want := range []model.ResponseType{model.ResponseTypeRESOLVED, model.ResponseTypeCACHED} {
			resp, resolveErr := r.Resolve(t.Context(), newRequest("hot.example.", dns.Type(dns.TypeA)))
			require.NoError(t, resolveErr)
			require.Equal(t, want, resp.RType)
		}
		require.EqualValues(t, 11, calls.Load())
	}
}

func TestPrefetchOnlyRefreshesPositiveAnswers(t *testing.T) {
	for _, kind := range []string{"positive", "NXDOMAIN", "NODATA"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, err := NewCachingResolver(t.Context(), config.Caching{
					Prefetching: true, PrefetchExpires: config.Duration(time.Hour),
					CacheTimeNegative: config.Duration(time.Minute),
				}, config.DNSSEC{Validate: true})
				require.NoError(t, err)
				var calls atomic.Int32
				r.Next(cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
					if calls.Add(1) > 1 && (req.Req.IsEdns0() == nil || !req.Req.IsEdns0().Do()) {
						t.Error("refresh omitted DNSSEC records")
					}
					result := cacheMissAnswer(req)
					if kind != "positive" {
						result.Res.Answer = nil
					}
					if kind == "NXDOMAIN" {
						result.Res.Rcode = dns.RcodeNameError
					}

					return result, nil
				}})
				resolve := func(want model.ResponseType) {
					t.Helper()
					resp, resolveErr := r.Resolve(t.Context(), newRequest("hot.example.", dns.Type(dns.TypeA)))
					require.NoError(t, resolveErr)
					require.Equal(t, want, resp.RType)
				}
				resolve(model.ResponseTypeRESOLVED)
				time.Sleep(55 * time.Second)
				resolve(model.ResponseTypeCACHED)
				synctest.Wait()
				if kind == "positive" {
					require.EqualValues(t, 2, calls.Load())
				} else {
					require.EqualValues(t, 1, calls.Load())
				}
			})
		})
	}
}
