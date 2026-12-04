package resolver

import (
	"sync/atomic"
	"testing"
)

func BenchmarkCachingResolverColdBurst(b *testing.B) {
	var calls atomic.Int32
	r := newCacheMissNetworkResolver(b, &calls)
	const clients = 64
	for b.Loop() {
		r.FlushCaches(b.Context())
		if err := runCacheMissBurst(b.Context(), r, clients); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(calls.Load())/float64(b.N), "exchanges/burst")
}
