package resolver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func BenchmarkBlockingReloadQuery(b *testing.B) {
	r, _ := newReloadTestResolver(b, `  denylists:
    ads:
      - |
        denied.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	for _, name := range []string{"denied.example", "allowed.example"} {
		for _, entry := range []struct {
			name    string
			resolve func(context.Context, *model.Request) (*model.Response, error)
		}{
			{name: "direct", resolve: r.current.Load().resolver.Resolve},
			{name: "reloadable", resolve: r.Resolve},
		} {
			b.Run(name+"/"+entry.name, func(b *testing.B) {
				request := newRequest(name, dns.Type(dns.TypeA))
				b.ReportAllocs()
				for b.Loop() {
					_, err := entry.resolve(b.Context(), request)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkBlockingReloadLargeLists(b *testing.B) {
	const entries = 100_000
	var domains strings.Builder
	for i := range entries {
		fmt.Fprintf(&domains, "domain-%d.example\n", i)
	}
	source := filepath.Join(b.TempDir(), "domains.txt")
	require.NoError(b, os.WriteFile(source, []byte(domains.String()), 0o600))
	r, _ := newReloadTestResolver(b, fmt.Sprintf(`  denylists:
    ads: [%q]
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`, source))
	runtime.GC()
	var active runtime.MemStats
	runtime.ReadMemStats(&active)
	peak := active.HeapAlloc
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		candidate, err := r.prepare(b.Context(), b.Context(), *r.current.Load().resolver.cfg, false)
		require.NoError(b, err)
		var prepared runtime.MemStats
		runtime.ReadMemStats(&prepared)
		peak = max(peak, prepared.HeapAlloc)
		runtime.KeepAlive(r)
		candidate.stop()
	}
	b.ReportMetric(float64(entries), "entries")
	b.ReportMetric(float64(peak-active.HeapAlloc), "extra-heap-B")
}
