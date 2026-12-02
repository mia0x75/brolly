package resolver

import "testing"

func TestCustomDNSResolverDirectLookupAllocationBudget(t *testing.T) {
	const maxBytesPerLookup = 4096
	result := testing.Benchmark(func(b *testing.B) {
		b.Helper()
		benchmarkCustomDNSMappingSize(b, 10000)
	})
	if got := result.AllocedBytesPerOp(); got > maxBytesPerLookup {
		t.Errorf("direct lookup allocated %d bytes, want at most %d regardless of mapping count", got, maxBytesPerLookup)
	}
}
