package resolver

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestCachingResolverCancelledPrefetchReturnsContextError(t *testing.T) {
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
	r.resultCache.Put(util.GenerateCacheKey(dns.Type(dns.TypeA), "cancel.example"), &packed, time.Nanosecond)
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
		t.Fatal("prefetch did not start")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelled request waited for shared prefetch")
	}
	once.Do(func() { close(release) })
}
