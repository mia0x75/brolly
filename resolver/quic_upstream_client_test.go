package resolver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mia0x75/denyzer/config"
	"github.com/miekg/dns"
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
	conn, release, err := client.getConnection(ctx, listener.Addr().String())
	require.NoError(t, err)
	defer release()
	var peer *quic.Conn
	select {
	case peer = <-accepted:
	case <-ctx.Done():
		t.Fatal("QUIC server did not accept the connection")
	}
	defer func() { require.NoError(t, peer.CloseWithError(0, "")) }()
	first, releaseStream, err := client.openStream(ctx, listener.Addr().String())
	require.NoError(t, err)
	defer releaseStream()
	_, err = first.Write([]byte{1})
	require.NoError(t, err)
	_, err = peer.AcceptStream(ctx)
	require.NoError(t, err)
	for _, canceled := range []bool{false, true} {
		wait, stop := context.WithTimeout(ctx, 30*time.Millisecond)
		if canceled {
			stop()
		}
		_, _, err = client.openStream(wait, listener.Addr().String())
		require.ErrorIs(t, err, wait.Err())
		stop()
		require.NoError(t, conn.Context().Err(), "one canceled query must not close another query's connection")
		_, err = first.Write([]byte{2})
		require.NoError(t, err)
	}
}

func TestQUICQueriesUseSelectedAddress(t *testing.T) {
	certServer := httptest.NewTLSServer(nil)
	cert := certServer.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certServer.Certificate())
	certServer.Close()
	serverTLS := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"doq"}}
	primary, err := quic.ListenAddr("127.0.0.1:0", serverTLS, nil)
	require.NoError(t, err)
	defer primary.Close()
	backup, err := quic.ListenAddr("127.0.0.1:0", serverTLS, nil)
	require.NoError(t, err)
	defer backup.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client := newQuicUpstreamClient(&tls.Config{RootCAs: roots}, config.QUICConfig{})
	defer client.Close()
	conn, release, err := client.getConnection(ctx, primary.Addr().String())
	require.NoError(t, err)
	defer release()
	peer, err := primary.Accept(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, peer.CloseWithError(0, "")) }()
	active, err := conn.OpenStreamSync(ctx)
	require.NoError(t, err)
	_, err = active.Write([]byte{1})
	require.NoError(t, err)
	defer active.CancelWrite(0)
	defer active.CancelRead(0)
	finished := make(chan error, 1)
	go func() {
		backupPeer, err := backup.Accept(ctx)
		if err != nil {
			finished <- err

			return
		}
		defer func() { _ = backupPeer.CloseWithError(0, "") }()
		stream, err := backupPeer.AcceptStream(ctx)
		if err != nil {
			finished <- err

			return
		}
		frame, err := io.ReadAll(stream)
		if err == nil {
			_, err = stream.Write(frame)
		}
		if err == nil {
			err = stream.Close()
		}
		if err != nil {
			finished <- err

			return
		}
		select {
		case <-backupPeer.Context().Done():
			finished <- nil
		case <-ctx.Done():
			finished <- ctx.Err()
		}
	}()
	msg := new(dns.Msg).SetQuestion("address.example.", dns.TypeA)
	response, _, err := client.callExternal(ctx, msg, backup.Addr().String())
	require.NoError(t, err)
	require.Equal(t, msg.Question, response.Question)
	require.Equal(t, msg.Id, response.Id)
	require.NoError(t, <-finished, "the temporary backup connection must close after the exchange")
	require.NoError(t, conn.Context().Err())
	_, err = active.Write([]byte{2})
	require.NoError(t, err, "the original connection's active stream must survive failover")
	same, releaseSame, err := client.getConnection(ctx, primary.Addr().String())
	require.NoError(t, err)
	defer releaseSame()
	require.Same(t, conn, same)
}
