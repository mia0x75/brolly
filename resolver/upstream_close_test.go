package resolver

import (
	"errors"
	"io"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/miekg/dns"
)

type closeErrorUpstream struct {
	upstreamClient

	err error
}

func (c closeErrorUpstream) Close() error { return c.err }

func TestUpstreamOwnedResolversClosePools(t *testing.T) {
	constructors := []struct {
		name string
		wrap func(*UpstreamResolver) Resolver
	}{
		{"leaf", func(leaf *UpstreamResolver) Resolver { return leaf }},
		{"parallel", func(leaf *UpstreamResolver) Resolver {
			return newParallelBestResolver(config.UpstreamGroup{}, []Resolver{leaf})
		}},
		{"strict", func(leaf *UpstreamResolver) Resolver {
			return newStrictResolver(config.UpstreamGroup{}, []Resolver{leaf})
		}},
		{"tree", func(leaf *UpstreamResolver) Resolver {
			return &UpstreamTreeResolver{branches: map[string]Resolver{"default": leaf}}
		}},
		{"conditional", func(leaf *UpstreamResolver) Resolver {
			return &ConditionalUpstreamResolver{mapping: map[string]Resolver{"example.com": leaf}}
		}},
		{"client_names", func(leaf *UpstreamResolver) Resolver {
			return &ClientNamesResolver{externalResolver: leaf}
		}},
		{"bootstrap", func(leaf *UpstreamResolver) Resolver {
			b := &Bootstrap{}
			leaf.bootstrap = b
			b.resolver = Chain(NewFilteringResolver(config.Filtering{}),
				newParallelBestResolver(config.UpstreamGroup{}, []Resolver{leaf}))

			return b
		}},
	}
	for _, tt := range constructors {
		t.Run(tt.name, func(t *testing.T) {
			addr := startIDExchangeServer(t, transportTCP, func(w dns.ResponseWriter, req *dns.Msg) {
				_ = w.WriteMsg(new(dns.Msg).SetReply(req))
			})
			pool := newConnPool(&dns.Client{Net: transportTCP}, 2, connPoolIdleTimeout, connPoolIdleTimeout)
			t.Cleanup(func() { _ = pool.Close() })
			if _, _, err := pool.exchange(t.Context(), new(dns.Msg).SetQuestion("example.com.", dns.TypeA), addr); err != nil {
				t.Fatal(err)
			}
			leaf := &UpstreamResolver{upstreamClient: &dnsUpstreamClient{pool: pool}}
			closer, ok := tt.wrap(leaf).(io.Closer)
			if !ok {
				t.Fatal("resolver does not expose its owned upstream's Close")
			}
			if err := closer.Close(); err != nil {
				t.Fatal(err)
			}
			if pool.openCount() != 0 {
				t.Error("resolver Close retained upstream connections")
			}
		})
	}
}

func TestUpstreamGroupCloseJoinsErrors(t *testing.T) {
	first, second := errors.New("first close"), errors.New("second close")
	leaves := []Resolver{
		&UpstreamResolver{upstreamClient: closeErrorUpstream{err: first}},
		&UpstreamResolver{upstreamClient: closeErrorUpstream{err: second}},
	}
	group := newParallelBestResolver(config.UpstreamGroup{}, leaves)
	closer, ok := Resolver(group).(io.Closer)
	if !ok {
		t.Fatal("group does not expose Close")
	}
	err := closer.Close()
	if !errors.Is(err, first) || !errors.Is(err, second) {
		t.Errorf("Close error = %v, want both upstream close errors", err)
	}
}

func TestUpstreamGroupsKeepSharedBootstrapOpen(t *testing.T) {
	addr := startIDExchangeServer(t, transportTCP, func(w dns.ResponseWriter, req *dns.Msg) {
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	pool := newConnPool(&dns.Client{Net: transportTCP}, 2, connPoolIdleTimeout, connPoolIdleTimeout)
	t.Cleanup(func() { _ = pool.Close() })
	if _, _, err := pool.exchange(t.Context(), new(dns.Msg).SetQuestion("example.com.", dns.TypeA), addr); err != nil {
		t.Fatal(err)
	}
	b := &Bootstrap{resolver: &UpstreamResolver{upstreamClient: &dnsUpstreamClient{pool: pool}}}
	groups := []io.Closer{
		newParallelBestResolver(config.UpstreamGroup{}, []Resolver{b}),
		newStrictResolver(config.UpstreamGroup{}, []Resolver{b}),
	}
	for _, group := range groups {
		if err := group.Close(); err != nil {
			t.Fatal(err)
		}
		if pool.openCount() != 1 {
			t.Fatalf("%T closed the borrowed bootstrap's upstream", group)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if pool.openCount() != 0 {
		t.Fatal("bootstrap owner did not close its upstream")
	}
}
