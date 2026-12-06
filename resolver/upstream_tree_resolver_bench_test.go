package resolver

import (
	"fmt"
	"log/slog"
	"net"
	"testing"

	"github.com/mia0x75/brolly/model"
)

func BenchmarkUpstreamGroupSelection(b *testing.B) {
	for _, count := range []int{5, 50} {
		b.Run(fmt.Sprintf("groups=%d", count), func(b *testing.B) {
			r := &UpstreamTreeResolver{branches: make(map[string]Resolver, count)}
			r.branches[upstreamDefaultCfgName] = nil
			for i := 1; i < count; i++ {
				group := fmt.Sprintf("198.51.%d.0/24", i)
				r.branches[group] = nil
				_, network, err := net.ParseCIDR(group)
				if err != nil {
					b.Fatal(err)
				}
				r.cidrs = append(r.cidrs, clientCIDR[string]{ipNet: network, value: group})
			}
			request := &model.Request{ClientIP: net.ParseIP("192.0.2.1"), ClientNames: []string{"unmatched-client"}}
			logger := slog.New(slog.DiscardHandler)
			b.ReportAllocs()
			for b.Loop() {
				if group := r.upstreamGroupByClient(b.Context(), logger, request); group != upstreamDefaultCfgName {
					b.Fatalf("group = %q, want default", group)
				}
			}
		})
	}
}
