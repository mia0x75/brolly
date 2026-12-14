package cache

import (
	"context"
	"testing"
	"time"
)

func BenchmarkPrefetchHit(b *testing.B) {
	c := NewPrefetchingCache[[]byte](b.Context(), Options{}, PrefetchingOptions[[]byte]{
		PrefetchExpires: time.Hour, PrefetchThreshold: 5,
		ReloadFn: func(context.Context, string) (*[]byte, time.Duration) {
			b.Error("unexpected refresh")

			return nil, 0
		},
	})
	defer c.Stop()
	data := make([]byte, 128)
	c.Put("hot", &data, time.Hour)
	b.ReportAllocs()
	for b.Loop() {
		_, _ = c.Get("hot")
	}
}
