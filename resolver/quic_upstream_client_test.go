package resolver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/miekg/dns"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlogwriter"
	"github.com/stretchr/testify/require"
)

func TestQUICWriteTimeoutReleasesStream(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	serverTLS, client := newQUICLifecycleTestClient(t)
	listener, err := quic.ListenAddr("127.0.0.1:0", serverTLS, &quic.Config{
		MaxIncomingStreams: 1, InitialStreamReceiveWindow: 64, MaxStreamReceiveWindow: 64,
	})
	require.NoError(t, err)
	defer listener.Close()
	conn, release, err := client.getConnection(ctx, listener.Addr().String())
	require.NoError(t, err)
	defer release()
	peer, err := listener.Accept(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, peer.CloseWithError(0, "")) }()
	query := new(dns.Msg).SetQuestion("timeout.example.", dns.TypeA)
	query.SetEdns0(4096, false)
	query.IsEdns0().Option = append(query.IsEdns0().Option, &dns.EDNS0_PADDING{Padding: make([]byte, 32768)})
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	failed := make(chan error, 1)
	go func() {
		_, _, exchangeErr := client.callExternal(short, query, listener.Addr().String())
		failed <- exchangeErr
	}()
	stream, err := peer.AcceptStream(ctx)
	require.NoError(t, err)
	select {
	case err = <-failed:
	case <-ctx.Done():
		t.Fatal("the query did not reach its write deadline")
	}
	var timeout net.Error
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Timeout())
	require.ErrorContains(t, err, "can't write to QUIC stream")
	require.NoError(t, conn.Context().Err(), "a failed query must keep the shared connection alive")
	require.NoError(t, stream.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = io.Copy(io.Discard, stream)
	var reset *quic.StreamError
	require.ErrorAs(t, err, &reset, "the failed query must terminate its sending direction")
	require.True(t, reset.Remote)
	_, _ = stream.Write([]byte{0})
	select {
	case <-stream.Context().Done():
	case <-ctx.Done():
		t.Fatal("the failed query did not cancel its receiving direction")
	}
	// Consume STOP_SENDING so the peer can release its stream credit.
	_, err = stream.Write([]byte{0})
	require.ErrorAs(t, err, &reset)
	require.True(t, reset.Remote)

	answered := make(chan error, 1)
	go func() {
		next, acceptErr := peer.AcceptStream(ctx)
		if acceptErr != nil {
			answered <- acceptErr

			return
		}
		frame, readErr := io.ReadAll(next)
		if readErr == nil {
			_, readErr = next.Write(frame)
		}
		if readErr == nil {
			readErr = next.Close()
		}
		answered <- readErr
	}()
	query = new(dns.Msg).SetQuestion("ok.", dns.TypeA)
	response, _, err := client.callExternal(ctx, query, listener.Addr().String())
	require.NoError(t, err, "the next query must recover the peer's only stream credit")
	require.Equal(t, query.Question, response.Question)
	require.Equal(t, query.Id, response.Id)
	require.NoError(t, <-answered)
	same, releaseSame, err := client.getConnection(ctx, listener.Addr().String())
	require.NoError(t, err)
	defer releaseSame()
	require.Same(t, conn, same, "stream cleanup must not replace the shared connection")
	require.NoError(t, peer.Context().Err())
}

func TestQUICConcurrentDialsPublishOneConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	serverTLS, client := newQUICLifecycleTestClient(t)
	closed := make(chan struct{}, 2)
	client.quicConfig.Tracer = func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace {
		return &quicLifecycleRecorder{closed: closed}
	}
	dialReady := make(chan struct{}, 2)
	dialGate := make(chan struct{})
	packetDialer := new(net.ListenConfig)
	client.packetDialer = func(ctx context.Context, _ string) (net.PacketConn, error) {
		packetConn, err := packetDialer.ListenPacket(ctx, "udp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		dialReady <- struct{}{}
		select {
		case <-dialGate:
			return packetConn, nil
		case <-ctx.Done():
			_ = packetConn.Close()

			return nil, ctx.Err()
		}
	}
	listener, entered, resume := gatedQUICLifecycleListener(t, serverTLS)
	defer resume()
	type result struct {
		conn    *quic.Conn
		release func()
		err     error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			conn, release, err := client.getConnection(ctx, listener.Addr().String())
			results <- result{conn, release, err}
		}()
	}
	for range 2 {
		select {
		case <-dialReady:
		case <-ctx.Done():
			t.Fatal("both QUIC dials must leave the connection mutex before dialing")
		}
	}
	close(dialGate)
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("both competing QUIC dials must reach the TLS handshake")
		}
	}
	resume()
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	defer first.release()
	defer second.release()
	require.Same(t, first.conn, second.conn, "competing dials for one address must reuse the published connection")
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("the redundant connection was leaked")
	}
	require.NoError(t, first.conn.Context().Err())
	require.NoError(t, client.Close())
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("the published connection was not closed")
	}
}

type quicLifecycleRecorder struct {
	closed chan<- struct{}
}

func (r *quicLifecycleRecorder) AddProducer() qlogwriter.Recorder { return r }
func (r *quicLifecycleRecorder) RecordEvent(qlogwriter.Event)     {}
func (r *quicLifecycleRecorder) Close() error {
	r.closed <- struct{}{}

	return nil
}

func TestQUICBlockedAlternateDialLeavesActiveConnectionAccessible(t *testing.T) {
	for _, operation := range []string{"reuse", "reset", "close"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			serverTLS, client := newQUICLifecycleTestClient(t)
			closed := make(chan struct{}, 3)
			client.quicConfig.Tracer = func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace {
				return &quicLifecycleRecorder{closed: closed}
			}
			primary, err := quic.ListenAddr("127.0.0.1:0", serverTLS, nil)
			require.NoError(t, err)
			defer primary.Close()
			active, release, err := client.getConnection(ctx, primary.Addr().String())
			require.NoError(t, err)
			defer release()
			_, err = primary.Accept(ctx)
			require.NoError(t, err)
			alternate, entered, resume := gatedQUICLifecycleListener(t, serverTLS)
			defer resume()
			dialed := make(chan error, 1)
			go func() {
				_, release, err := client.getConnection(ctx, alternate.Addr().String())
				if err == nil {
					release()
				}
				dialed <- err
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("alternate handshake did not start")
			}
			operated := make(chan error, 1)
			go func() {
				operated <- operateQUICLifecycleClient(ctx, client, active, primary.Addr().String(), operation)
			}()
			select {
			case err := <-operated:
				require.NoError(t, err)
			case <-time.After(250 * time.Millisecond):
				t.Error("active connection operation waited for the alternate handshake")
				resume()
				require.NoError(t, <-operated)
			}
			if operation == "close" {
				select {
				case <-closed:
				case <-ctx.Done():
					t.Fatal("Close did not close the active connection")
				}
			}
			resume()
			err = <-dialed
			if operation == "close" {
				require.ErrorIs(t, err, net.ErrClosed, "Close must invalidate pending publication")
				select {
				case <-closed:
				case <-ctx.Done():
					t.Fatal("the late dial connection was leaked after Close")
				}
				reopened, release, err := client.getConnection(ctx, primary.Addr().String())
				require.NoError(t, err, "a call started after Close may reopen the reusable client")
				defer release()
				require.NotSame(t, active, reopened)
				client.resetConnection(active)
				require.NoError(t, reopened.Context().Err(), "a stale reset must not close the replacement")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func operateQUICLifecycleClient(ctx context.Context, client *quicUpstreamClient, active *quic.Conn, addr, operation string) error {
	switch operation {
	case "reuse":
		conn, release, err := client.getConnection(ctx, addr)
		if err == nil {
			release()
			if conn != active {
				return errors.New("active connection was replaced during alternate dial")
			}
		}

		return err
	case "reset":
		client.resetConnection(active)

		return nil
	default:
		return client.Close()
	}
}

func newQUICLifecycleTestClient(t *testing.T) (*tls.Config, *quicUpstreamClient) {
	t.Helper()
	certServer := httptest.NewTLSServer(nil)
	cert := certServer.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certServer.Certificate())
	certServer.Close()
	client := newQuicUpstreamClient(&tls.Config{RootCAs: roots}, config.QUICConfig{})
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	return &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"doq"}}, client
}

func gatedQUICLifecycleListener(t *testing.T, serverTLS *tls.Config) (*quic.Listener, <-chan struct{}, func()) {
	t.Helper()
	entered := make(chan struct{}, 2)
	gate := make(chan struct{})
	var once sync.Once
	resume := func() { once.Do(func() { close(gate) }) }
	baseTLS := serverTLS
	serverTLS = serverTLS.Clone()
	serverTLS.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		entered <- struct{}{}
		select {
		case <-gate:
		case <-hello.Context().Done():
		}

		return baseTLS, nil
	}
	listener, err := quic.ListenAddr("127.0.0.1:0", serverTLS, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	t.Cleanup(resume)

	return listener, entered, resume
}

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
