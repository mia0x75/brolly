package resolver

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"

	"github.com/creasty/defaults"
	"github.com/miekg/dns"
)

// benchBackend is a zero-overhead next resolver that always returns a cacheable
// A-record answer for the requested name, so the cache can be warmed before measuring.
type benchBackend struct {
	NoOpResolver
}

func (benchBackend) Resolve(_ context.Context, req *model.Request) (*model.Response, error) {
	resp := new(dns.Msg)
	resp.SetReply(req.Req)

	rr, err := dns.NewRR(req.Req.Question[0].Name + " 3600 IN A 1.2.3.4")
	if err != nil {
		return nil, err
	}

	resp.Answer = []dns.RR{rr}

	return &model.Response{Res: resp, RType: model.ResponseTypeRESOLVED, Reason: "BENCH"}, nil
}

// BenchmarkCachingResolverResolve drives Resolve on a pre-warmed result cache
// under concurrency (every iteration is a cache hit). Run before/after sharding:
//
//	go test -run=^$ -bench=BenchmarkCachingResolverResolve -benchmem -cpu=1,2,4,8 ./resolver/
func BenchmarkCachingResolverResolve(b *testing.B) {
	// The working set must fit so this measures hits rather than capacity evictions.
	const numDomains = 5_000

	cfg := config.Caching{}
	if err := defaults.Set(&cfg); err != nil {
		b.Fatal(err)
	}
	cfg.MaxItemsCount = numDomains * 2

	ctx := b.Context()

	sut, err := NewCachingResolver(ctx, cfg, config.DNSSEC{})
	if err != nil {
		b.Fatal(err)
	}

	sut.Next(benchBackend{})

	reqs := make([]*model.Request, numDomains)
	for i := range reqs {
		reqs[i] = newRequest(fmt.Sprintf("domain%d.example.", i), dns.Type(dns.TypeA))
	}

	// warm the cache: each first Resolve is a miss that fills the cache
	for _, r := range reqs {
		if _, err := sut.Resolve(ctx, r); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()

	var misses atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			response, err := sut.Resolve(ctx, reqs[i%numDomains])
			if err != nil || response == nil || response.RType != model.ResponseTypeCACHED {
				misses.Add(1)
			}
			i++
		}
	})
	if count := misses.Load(); count != 0 {
		b.Fatalf("measured %d misses in a cache-hit benchmark", count)
	}
}
