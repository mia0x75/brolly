package resolver

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

type orderedHostsReader struct {
	io.ReadCloser

	accepted func()
}

func (r orderedHostsReader) Commit() error {
	r.accepted()

	return nil
}

func TestHostsSourceOrderIgnoresCompletionOrder(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		want                string
	}{
		{name: "primary", first: "192.0.2.1 shared\n", second: "192.0.2.2 shared\n", want: "192.0.2.2"},
		{name: "alias", first: "192.0.2.1 first shared\n", second: "192.0.2.2 second shared\n", want: "192.0.2.2"},
		{name: "primary over later alias", first: "192.0.2.1 shared\n", second: "192.0.2.2 second shared\n", want: "192.0.2.1"},
		{name: "later primary", first: "192.0.2.1 first shared\n", second: "192.0.2.2 shared\n", want: "192.0.2.2"},
		{name: "same source last line", first: "192.0.2.1 shared\n", second: "192.0.2.2 shared\n192.0.2.3 shared\n", want: "192.0.2.3"},
		{name: "IPv6", first: "2001:db8::1 shared\n", second: "2001:db8::2 shared\n", want: "2001:db8::2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, delayed := range []string{"a", "b"} {
				cfg := config.HostsFile{
					Sources: config.NewBytesSources("https://lists.example/a", "https://lists.example/b"),
					Loading: config.SourceLoading{Concurrency: 2},
				}
				r := &HostsFileResolver{configurable: withConfig(&cfg), typed: withType("hosts_file")}
				r.hosts.Store(&splitHostsFileData{})
				accepted := make(chan struct{})
				r.downloader = hostsRefreshDownloader(func(ctx context.Context, link string) (io.ReadCloser, error) {
					name := strings.TrimPrefix(link, "https://lists.example/")
					body := tc.first
					if name == "b" {
						body = tc.second
					}
					reader := io.NopCloser(strings.NewReader(body))
					if name == delayed {
						select {
						case <-accepted:
							return reader, nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}

					return orderedHostsReader{ReadCloser: reader, accepted: func() { close(accepted) }}, nil
				})
				require.NoError(t, r.loadSources(t.Context()))
				qtype := dns.Type(dns.TypeA)
				if net.ParseIP(tc.want).To4() == nil {
					qtype = dns.Type(dns.TypeAAAA)
				}
				require.Equal(t, net.ParseIP(tc.want), r.hosts.Load().getIP(qtype, "shared"), "delayed source %s", delayed)
				require.Contains(t, r.LookupReverse(net.ParseIP(tc.want)), "shared")
			}
		})
	}
}
