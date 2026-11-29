package resolver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mia0x75/denyzer/config"
	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"
)

func TestCanceledStreamWaitKeepsSharedQUICConnection(t *testing.T) {
	certServer := httptest.NewTLSServer(nil)
	cert := certServer.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certServer.Certificate())
	certServer.Close()
	listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert}, NextProtos: []string{"doq"},
	}, &quic.Config{MaxIncomingStreams: 1})
	require.NoError(t, err)
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client := newQuicUpstreamClient(&tls.Config{RootCAs: roots}, config.QUICConfig{})
	defer client.Close()
	accepted := make(chan *quic.Conn, 1)
	go func() {
		peer, acceptErr := listener.Accept(ctx)
		if acceptErr == nil {
			accepted <- peer
		}
	}()
	conn, err := client.getConnection(ctx, listener.Addr().String())
	require.NoError(t, err)
	var peer *quic.Conn
	select {
	case peer = <-accepted:
	case <-ctx.Done():
		t.Fatal("QUIC server did not accept the connection")
	}
	defer func() { require.NoError(t, peer.CloseWithError(0, "")) }()
	first, err := client.openStream(ctx, conn, listener.Addr().String())
	require.NoError(t, err)
	_, err = first.Write([]byte{1})
	require.NoError(t, err)
	_, err = peer.AcceptStream(ctx)
	require.NoError(t, err)
	for _, canceled := range []bool{false, true} {
		wait, stop := context.WithTimeout(ctx, 30*time.Millisecond)
		if canceled {
			stop()
		}
		_, err = client.openStream(wait, conn, listener.Addr().String())
		require.ErrorIs(t, err, wait.Err())
		stop()
		require.NoError(t, conn.Context().Err(), "one canceled query must not close another query's connection")
		_, err = first.Write([]byte{2})
		require.NoError(t, err)
	}
}
