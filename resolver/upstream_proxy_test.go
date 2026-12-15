package resolver

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestDoHDefaultsToNoProxy(t *testing.T) {
	client := createHTTPUpstreamClient(upstreamConfig{}, nil).(*httpUpstreamClient)
	require.Nil(t, client.client.Transport.(*http.Transport).Proxy)
}

func TestDoTStartsTLSInsideSOCKS5Tunnel(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	firstByte := make(chan byte, 1)
	go func() {
		defer close(firstByte)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var buf [10]byte
		if _, err := io.ReadFull(conn, buf[:3]); err != nil {
			return
		}
		_, _ = conn.Write([]byte{5, 0})
		if _, err := io.ReadFull(conn, buf[:]); err != nil || buf[1] != 1 {
			return
		}
		_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		if _, err := io.ReadFull(conn, buf[:1]); err == nil {
			firstByte <- buf[0]
		}
	}()
	cfg := newUpstreamConfig(config.Upstream{Net: config.NetProtocolTcpTls, Host: "dns.example", Proxy: "gateway"},
		config.Upstreams{ProxyProfiles: map[string]config.Secret{"gateway": config.Secret("socks5://" + listener.Addr().String())}})
	client := createUpstreamClient(cfg)
	_, _, err = client.callExternal(ctx, new(dns.Msg).SetQuestion("example.", dns.TypeA), "192.0.2.1:853")
	require.Error(t, err)
	_ = listener.Close()
	require.Equal(t, byte(22), <-firstByte, "expected a TLS handshake record, got %v", err)
}
