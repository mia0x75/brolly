package resolver

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mia0x75/denyzer/config"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestUpstreamResolverUDPTimeoutLeavesTCPBudget(t *testing.T) {
	for _, parentTimeout := range []time.Duration{0, 200 * time.Millisecond} {
		t.Run(parentTimeout.String(), func(t *testing.T) {
			var udpCalls, tcpCalls atomic.Int32
			upstream := startBudgetUpstream(t,
				func(dns.ResponseWriter, *dns.Msg) { udpCalls.Add(1) },
				func(w dns.ResponseWriter, req *dns.Msg) {
					tcpCalls.Add(1)
					_ = w.WriteMsg(mockReply(req, rrAnswerFn("example.com. 60 IN A 192.0.2.1")(req)))
				})
			sut := newUpstreamResolverUnchecked(newUpstreamConfig(upstream,
				config.Upstreams{Timeout: config.Duration(2 * time.Second)}), &Bootstrap{})
			t.Cleanup(func() { require.NoError(t, sut.upstreamClient.Close()) })

			ctx := t.Context()
			if parentTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, parentTimeout)
				defer cancel()
			}

			response, err := sut.Resolve(ctx, newRequest("example.com.", dns.Type(dns.TypeA)))
			require.NoError(t, err)
			require.NoError(t, ctx.Err())
			require.Len(t, response.Res.Answer, 1)
			require.Equal(t, "example.com.\t60\tIN\tA\t192.0.2.1", response.Res.Answer[0].String())
			require.EqualValues(t, 1, udpCalls.Load())
			require.EqualValues(t, 1, tcpCalls.Load())
		})
	}
}

func TestUpstreamResolverFallbackCancellation(t *testing.T) {
	for _, stage := range []string{transportUDP, transportTCP} {
		t.Run(stage, func(t *testing.T) {
			received := make(chan struct{}, 1)
			blackhole := func(dns.ResponseWriter, *dns.Msg) {
				select {
				case received <- struct{}{}:
				default:
				}
			}
			udp := blackhole
			if stage == transportTCP {
				udp = func(w dns.ResponseWriter, req *dns.Msg) {
					resp := new(dns.Msg).SetReply(req)
					resp.Truncated = true
					_ = w.WriteMsg(resp)
				}
			}
			upstream := startBudgetUpstream(t, udp, blackhole)
			sut := newUpstreamResolverUnchecked(newUpstreamConfig(upstream,
				config.Upstreams{Timeout: config.Duration(2 * time.Second)}), &Bootstrap{})
			t.Cleanup(func() { require.NoError(t, sut.upstreamClient.Close()) })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				defer close(done)
				_, err := sut.Resolve(ctx, newRequest("example.com.", dns.Type(dns.TypeA)))
				done <- err
			}()
			t.Cleanup(func() {
				cancel()
				if err, ok := <-done; ok {
					require.ErrorIs(t, err, context.Canceled)
				}
			})
			select {
			case <-received:
			case <-time.After(time.Second):
				t.Fatal("upstream did not receive the query")
			}
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(200 * time.Millisecond):
				t.Fatal("cancellation did not interrupt the DNS exchange")
			}
		})
	}
}

func TestDNSUpstreamFallbackContext(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		answer  bool
	}{
		{name: "no deadline", answer: true},
		{name: "expired deadline", timeout: -time.Nanosecond},
		{name: "total deadline", timeout: 200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := startBudgetUpstream(t, func(dns.ResponseWriter, *dns.Msg) {},
				func(w dns.ResponseWriter, req *dns.Msg) {
					if tc.answer {
						_ = w.WriteMsg(new(dns.Msg).SetReply(req))
					}
				})
			client := &dnsUpstreamClient{
				udpClient: &dns.Client{Net: transportUDP, Timeout: 50 * time.Millisecond},
				tcpClient: &dns.Client{Net: transportTCP},
			}
			ctx := t.Context()
			if tc.timeout != 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			start := time.Now()
			resp, _, err := client.callExternal(ctx, new(dns.Msg).SetQuestion("example.com.", dns.TypeA),
				client.fmtURL(net.ParseIP(upstream.Host), upstream.Port, ""))
			if tc.answer {
				require.NoError(t, err)
				require.True(t, resp.Response)
			} else {
				require.Error(t, err)
				require.Less(t, time.Since(start), 350*time.Millisecond)
			}
		})
	}
}

func TestDNSUpstreamRetainsTruncatedAnswerOnTCPTimeout(t *testing.T) {
	upstream := startBudgetUpstream(t, func(w dns.ResponseWriter, req *dns.Msg) {
		resp := new(dns.Msg).SetReply(req)
		resp.Truncated = true
		_ = w.WriteMsg(resp)
	}, func(dns.ResponseWriter, *dns.Msg) {})
	client := &dnsUpstreamClient{
		udpClient: &dns.Client{Net: transportUDP},
		tcpClient: &dns.Client{Net: transportTCP},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	resp, _, err := client.callExternal(ctx, new(dns.Msg).SetQuestion("example.com.", dns.TypeA),
		client.fmtURL(net.ParseIP(upstream.Host), upstream.Port, ""))
	require.NoError(t, err)
	require.True(t, resp.Truncated)
}

func startBudgetUpstream(t *testing.T, udp, tcp dns.HandlerFunc) config.Upstream {
	t.Helper()
	var listenConfig net.ListenConfig
	udpConn, err := listenConfig.ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = udpConn.Close() })
	tcpListener, err := listenConfig.Listen(t.Context(), "tcp4", udpConn.LocalAddr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tcpListener.Close() })
	for _, server := range []*dns.Server{
		{PacketConn: udpConn, Handler: udp},
		{Listener: tcpListener, Handler: tcp},
	} {
		started := make(chan struct{})
		done := make(chan error, 1)
		server.NotifyStartedFunc = func() { close(started) }
		go func() { done <- server.ActivateAndServe() }()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("start DNS server: %v", err)
		}
		t.Cleanup(func() {
			require.NoError(t, server.Shutdown())
			require.NoError(t, <-done)
		})
	}

	return config.Upstream{
		Net: config.NetProtocolTcpUdp, Host: "127.0.0.1",
		Port: uint16(udpConn.LocalAddr().(*net.UDPAddr).Port),
	}
}
