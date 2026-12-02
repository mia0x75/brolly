package resolver

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
)

func BenchmarkCustomDNSResolverMappingSize(b *testing.B) {
	for _, count := range []int{1, 1000, 10000} {
		b.Run(fmt.Sprintf("mappings=%d", count), func(b *testing.B) {
			benchmarkCustomDNSMappingSize(b, count)
		})
	}
}

func benchmarkCustomDNSMappingSize(b *testing.B, count int) {
	b.Helper()
	cfg := config.CustomDNS{Mapping: make(config.CustomDNSMapping, count), CustomTTL: config.Duration(time.Hour)}
	for i := range count {
		name := fmt.Sprintf("host%d.example.", i)
		cfg.Mapping[name] = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET},
			A:   net.IPv4(192, 0, 2, 1),
		}}
	}
	resolver := NewCustomDNSResolver(cfg)
	request := newRequest("host0.example.", dns.Type(dns.TypeA))
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		response, err := resolver.Resolve(ctx, request)
		if err != nil {
			b.Fatal(err)
		}
		if response.RType != model.ResponseTypeCUSTOMDNS || len(response.Res.Answer) != 1 {
			b.Fatal("direct mapping did not return one custom DNS answer")
		}
	}
}
