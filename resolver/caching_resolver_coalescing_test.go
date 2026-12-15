package resolver

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
)

type cacheMissBackend struct {
	NoOpResolver

	resolve func(context.Context, *model.Request) (*model.Response, error)
}

func (r cacheMissBackend) Resolve(ctx context.Context, req *model.Request) (*model.Response, error) {
	return r.resolve(ctx, req)
}

func cacheMissAnswer(req *model.Request) *model.Response {
	msg := new(dns.Msg).SetReply(req.Req)
	msg.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: req.Req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
		A:   net.IPv4(192, 0, 2, 1),
	}}

	return &model.Response{Res: msg, RType: model.ResponseTypeRESOLVED, Reason: "upstream"}
}

func newCacheMissResolver(tb testing.TB, next Resolver) *CachingResolver {
	tb.Helper()
	r, err := NewCachingResolver(tb.Context(), config.Caching{}, config.DNSSEC{Validate: true})
	if err != nil {
		tb.Fatal(err)
	}
	r.Next(next)

	return r
}

func TestCachingResolverCoalescesColdMisses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const clients = 64
		release := make(chan struct{})
		var calls atomic.Int32
		r := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
			calls.Add(1)
			<-release

			response := cacheMissAnswer(req)
			response.Diagnostics = &model.ResponseDiagnostics{Upstream: "dns.example", Matches: []model.RuleMatch{
				{ListType: "allowlist", Group: "ads", Rule: "cold.example", RuleType: "exact", Source: "inline"},
			}}

			return response, nil
		}})
		responses := make([]*model.Response, clients)
		errs := make([]error, clients)
		requests := make([]*model.Request, clients)
		var wg sync.WaitGroup
		for i := range clients {
			req := newRequest("cold.example.", dns.Type(dns.TypeA))
			req.Req.Id = uint16(i)
			requests[i] = req
			wg.Go(func() { responses[i], errs[i] = r.Resolve(t.Context(), req) })
		}
		synctest.Wait()
		got := calls.Load()
		close(release)
		wg.Wait()
		if got != 1 {
			t.Errorf("concurrent cold misses made %d upstream calls, want 1", got)
		}
		for i, response := range responses {
			if errs[i] != nil {
				t.Fatal(errs[i])
			}
			if response.Res.Id != uint16(i) || requests[i].Req.Id != uint16(i) {
				t.Errorf("request %d did not retain its DNS ID", i)
			}
			if response.Reason != "upstream" || response.RType != model.ResponseTypeRESOLVED {
				t.Errorf("request %d lost upstream response metadata", i)
			}
		}
		responses[0].Res.Answer[0].Header().Ttl = 0
		responses[0].Reason = "changed"
		responses[0].Diagnostics.Upstream = "changed"
		responses[0].Diagnostics.Matches[0].Rule = "changed"
		for _, response := range responses[1:] {
			if response.Res.Answer[0].Header().Ttl != 60 || response.Reason != "upstream" {
				t.Fatal("waiters share a mutable response")
			}
			if response.Diagnostics.Upstream != "dns.example" || response.Diagnostics.Matches[0].Rule != "cold.example" {
				t.Fatal("waiters share mutable diagnostics")
			}
		}
	})
}

func TestCachingResolverCoalescingScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*model.Request)
	}{
		{name: "client IP", change: func(r *model.Request) { r.ClientIP = net.IPv4(192, 0, 2, 2) }},
		{name: "client names", change: func(r *model.Request) { r.ClientNames = []string{"another-client"} }},
		{name: "client ID", change: func(r *model.Request) { r.RequestClientID = "another-client" }},
		{name: "protocol", change: func(r *model.Request) { r.Protocol = model.RequestProtocolTCP }},
		{name: "CD", change: func(r *model.Request) { r.Req.CheckingDisabled = true }},
		{name: "AD", change: func(r *model.Request) { r.Req.AuthenticatedData = true }},
		{name: "DO", change: func(r *model.Request) { r.Req.SetEdns0(1232, true) }},
		{name: "EDNS size", change: func(r *model.Request) { r.Req.SetEdns0(4096, false) }},
		{name: "EDNS cookie", change: func(r *model.Request) {
			r.Req.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_COOKIE{Code: dns.EDNS0COOKIE, Cookie: "0001020304050607"}}
		}},
		{name: "ECS", change: func(r *model.Request) {
			r.Req.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_SUBNET{
				Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24, Address: net.IPv4(192, 0, 2, 0),
			}}
		}},
		{name: "class", change: func(r *model.Request) { r.Req.Question[0].Qclass = dns.ClassCHAOS }},
		{name: "RD", change: func(r *model.Request) { r.Req.RecursionDesired = false }},
		{name: "DNSSEC retry", change: func(r *model.Request) { r.AskedAgain = true }},
		{name: "management diagnostics", change: func(r *model.Request) { r.Diagnostics = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				var calls atomic.Int32
				r := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
					calls.Add(1)
					<-release

					return cacheMissAnswer(req), nil
				}})
				var wg sync.WaitGroup
				for i := range 2 {
					req := newRequest("scope.example.", dns.Type(dns.TypeA))
					req.Req.SetEdns0(1232, false)
					if i == 1 {
						tc.change(req)
					}
					original := req.Req.Copy()
					wg.Go(func() {
						if _, err := r.Resolve(t.Context(), req); err != nil {
							t.Error(err)
						}
						if !reflect.DeepEqual(req.Req.Copy(), original) {
							t.Error("resolution changed the caller's DNS message")
						}
					})
				}
				synctest.Wait()
				got := calls.Load()
				close(release)
				wg.Wait()
				if got != 2 {
					t.Errorf("requests with different scope made %d calls, want 2", got)
				}
			})
		})
	}
}

func TestCachingResolverCoalescingBypassesClientDependentChains(t *testing.T) {
	for _, clientViews := range []bool{false, true} {
		name := "generated ECS"
		if clientViews {
			name = "upstream groups"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testCacheMissClientDependentChain(t, clientViews)
			})
		})
	}
}

func testCacheMissClientDependentChain(t *testing.T, clientViews bool) {
	t.Helper()
	release := make(chan struct{})
	var calls atomic.Int32
	backend := func(last byte) Resolver {
		return cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
			calls.Add(1)
			<-release
			response := cacheMissAnswer(req)
			if record, ok := response.Res.Answer[0].(*dns.A); ok {
				record.A = net.IPv4(192, 0, 2, last)
			}

			return response, nil
		}}
	}
	var next Resolver = Chain(NewECSResolver(config.ECS{IPv4Mask: 24}), backend(1))
	if clientViews {
		next = &UpstreamTreeResolver{
			configurable: withConfig(&config.Upstreams{}),
			typed:        withType(upstreamTreeResolverType),
			branches: map[string]Resolver{
				upstreamDefaultCfgName: backend(1),
				"192.0.2.2":            backend(2),
			},
		}
	}
	r := newCacheMissResolver(t, next)
	var wg sync.WaitGroup
	for i := range 2 {
		req := newRequest("view.example.", dns.Type(dns.TypeA))
		req.ClientIP = net.IPv4(192, 0, 2, 1)
		if clientViews && i == 1 {
			req.ClientIP = net.IPv4(192, 0, 2, 2)
		}
		wg.Go(func() {
			response, err := r.Resolve(t.Context(), req)
			if err != nil {
				t.Error(err)

				return
			}
			want := "192.0.2.1"
			if clientViews && i == 1 {
				want = "192.0.2.2"
			}
			if got := response.Res.Answer[0].String(); got != "view.example.\t60\tIN\tA\t"+want {
				t.Errorf("client view answer = %s, want %s", got, want)
			}
		})
	}
	synctest.Wait()
	got := calls.Load()
	close(release)
	wg.Wait()
	if got != 2 || r.EntryCount() != 0 {
		t.Errorf("client-dependent chain: upstream calls = %d, cached entries = %d", got, r.EntryCount())
	}
}

func TestCachingResolverCoalescingCancellation(t *testing.T) {
	for _, cancelLeader := range []bool{false, true} {
		name := "follower"
		if cancelLeader {
			name = "leader"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testCacheMissCancellation(t, cancelLeader)
			})
		})
	}
}

func testCacheMissCancellation(t *testing.T, cancelLeader bool) {
	t.Helper()
	release := make(chan struct{})
	var calls atomic.Int32
	r := newCacheMissResolver(t, cacheMissBackend{resolve: func(ctx context.Context, req *model.Request) (*model.Response, error) {
		calls.Add(1)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return cacheMissAnswer(req), nil
		}
	}})
	var cancel [2]context.CancelFunc
	var done [2]chan error
	for i := range 2 {
		ctx, stop := context.WithCancel(t.Context())
		cancel[i] = stop
		defer stop()
		done[i] = make(chan error, 1)
		go func() {
			_, err := r.Resolve(ctx, newRequest("cancel.example.", dns.Type(dns.TypeA)))
			done[i] <- err
		}()
		synctest.Wait()
	}
	canceled := 1
	if cancelLeader {
		canceled = 0
	}
	cancel[canceled]()
	synctest.Wait()
	if err := <-done[canceled]; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled waiter returned %v", err)
	}
	select {
	case err := <-done[1-canceled]:
		t.Fatalf("live waiter returned before its answer: %v", err)
	default:
	}
	close(release)
	if err := <-done[1-canceled]; err != nil {
		t.Fatalf("another waiter's cancellation failed the live request: %v", err)
	}
	want := int32(1)
	if cancelLeader {
		want = 2
	}
	if got := calls.Load(); got != want {
		t.Errorf("upstream calls = %d, want %d", got, want)
	}
}

func TestCachingResolverCoalescingOwnsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		r := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
			<-release
			req.Req.Question[0].Name = "changed.example."
			req.ClientIP[0] ^= 0xff
			req.ClientNames[0] = "changed"

			return cacheMissAnswer(req), nil
		}})
		req := newRequestWithClient("owned.example.", dns.Type(dns.TypeA), "192.0.2.1", "original")
		original := req.Req.Copy()
		originalIP := append(net.IP(nil), req.ClientIP...)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := r.Resolve(ctx, req)
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request returned %v", err)
		}
		close(release)
		synctest.Wait()
		if !reflect.DeepEqual(req.Req.Copy(), original) || !req.ClientIP.Equal(originalIP) || req.ClientNames[0] != "original" {
			t.Fatal("an abandoned upstream call mutated its caller's request")
		}
	})
}

func TestCachingResolverCoalescingKeepsFailureRepliesPrivate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const clients = 8
		release := make(chan struct{})
		r := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
			<-release
			msg := new(dns.Msg).SetRcode(req.Req, dns.RcodeServerFailure)

			return &model.Response{Res: msg}, nil
		}})
		errs := make([]error, clients)
		responses := make([]*model.Response, clients)
		var wg sync.WaitGroup
		for i := range clients {
			wg.Go(func() {
				req := newRequest("failure.example.", dns.Type(dns.TypeA))
				req.Req.Id = uint16(i)
				responses[i], errs[i] = r.Resolve(t.Context(), req)
			})
		}
		synctest.Wait()
		close(release)
		wg.Wait()
		seen := make(map[*dns.Msg]bool, clients)
		for i, err := range errs {
			if err != nil || responses[i] == nil {
				t.Fatalf("request %d lost its upstream failure reply: %v", i, err)
			}
			reply := responses[i].Res
			if seen[reply] || reply.Id != uint16(i) || reply.Rcode != dns.RcodeServerFailure {
				t.Errorf("request %d received another caller's mutable failure reply", i)
			}
			seen[reply] = true
		}
	})
}

func TestCachingResolverCoalescingPanicReturnsError(t *testing.T) {
	r := newCacheMissResolver(t, cacheMissBackend{resolve: func(context.Context, *model.Request) (*model.Response, error) {
		panic("downstream failed")
	}})
	_, err := r.Resolve(t.Context(), newRequest("panic.example.", dns.Type(dns.TypeA)))
	if err == nil || !strings.Contains(err.Error(), "downstream failed") {
		t.Fatalf("downstream panic returned %v, want a resolution error", err)
	}
}

func TestCachingResolverCoalescingRealUpstream(t *testing.T) {
	var calls atomic.Int32
	r := newCacheMissNetworkResolver(t, &calls)
	const clients = 64
	if err := runCacheMissBurst(t.Context(), r, clients); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("%d concurrent cold queries made %d network exchanges, want 1", clients, got)
	}
}

func newCacheMissNetworkResolver(tb testing.TB, calls *atomic.Int32) *CachingResolver {
	tb.Helper()
	lc := net.ListenConfig{}
	conn, err := lc.ListenPacket(tb.Context(), "udp4", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	started := make(chan struct{})
	server := &dns.Server{
		PacketConn:        conn,
		NotifyStartedFunc: func() { close(started) },
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, msg *dns.Msg) {
			calls.Add(1)
			time.Sleep(20 * time.Millisecond)
			_ = w.WriteMsg(cacheMissAnswer(&model.Request{Req: msg}).Res)
		}),
	}
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	<-started
	tb.Cleanup(func() {
		if err := server.Shutdown(); err != nil {
			tb.Error(err)
		}
		if err := <-done; err != nil {
			tb.Error(err)
		}
	})
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		tb.Fatal("DNS listener did not return a UDP address")
	}
	cfg := config.Upstreams{Timeout: config.Duration(time.Second), Strategy: config.UpstreamStrategyParallelBest}
	upstreamCfg := newUpstreamConfig(config.Upstream{
		Net: config.NetProtocolTcpUdp, Host: addr.IP.String(), Port: uint16(addr.Port),
	}, cfg)
	upstream := newUpstreamResolverUnchecked(upstreamCfg, &Bootstrap{})
	tb.Cleanup(func() {
		if err := upstream.Close(); err != nil {
			tb.Error(err)
		}
	})
	group := newParallelBestResolver(config.NewUpstreamGroup("default", cfg, []config.Upstream{upstreamCfg.Upstream}), []Resolver{upstream})

	return newCacheMissResolver(tb, Chain(NewECSResolver(config.ECS{}), group))
}

func runCacheMissBurst(ctx context.Context, r *CachingResolver, clients int) error {
	start := make(chan struct{})
	errs := make(chan error, clients)
	for i := range clients {
		go func() {
			req := newRequest("network.example.", dns.Type(dns.TypeA))
			req.Req.Id = uint16(i)
			<-start
			response, err := r.Resolve(ctx, req)
			if err == nil && response.Res.Id != uint16(i) {
				err = errors.New("response has another request's ID")
			}
			errs <- err
		}()
	}
	close(start)
	var result error
	for range clients {
		result = errors.Join(result, <-errs)
	}

	return result
}
