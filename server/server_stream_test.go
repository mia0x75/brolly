package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/resolver"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestDNSStreamWriteDeadline(t *testing.T) {
	for _, network := range []string{networkTCP, networkTCPTLS} {
		t.Run(network, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := startStreamTestServer(t, network, 0, nil)
				query := new(dns.Msg).SetQuestion("stream.example.", dns.TypeA)
				require.NoError(t, srv.client.WriteMsg(query))
				<-srv.entered
				select {
				case <-srv.handled:
				case <-time.After(3 * time.Second):
					t.Fatal("DNS response write stayed blocked beyond its deadline")
				}
			})
		})
	}
}

func TestDNSStreamWriteDeadlineRefreshesForEachResponse(t *testing.T) {
	for _, network := range []string{networkTCP, networkTCPTLS} {
		t.Run(network, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := startStreamTestServer(t, network, 0, nil)
				for range 2 {
					query := new(dns.Msg).SetQuestion("stream.example.", dns.TypeA)
					require.NoError(t, srv.client.WriteMsg(query))
					response, err := srv.client.ReadMsg()
					require.NoError(t, err)
					require.Equal(t, query.Id, response.Id)
					require.Len(t, response.Answer, 1)
					<-srv.handled
					time.Sleep(3 * time.Second)
				}
			})
		})
	}
}

func TestDNSStreamTLSHandshakeWriteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := startStreamTestServer(t, networkTCPTLS, 0, nil)
		conn, ok := srv.client.Conn.(*tls.Conn)
		require.True(t, ok)
		client := tls.Client(&streamHandshakeWriteOnlyConn{Conn: conn.NetConn()}, &tls.Config{
			MinVersion: tls.VersionTLS12, ServerName: "id-stream.example.test",
		})
		require.ErrorIs(t, client.HandshakeContext(t.Context()), io.EOF)
		time.Sleep(3 * time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.NoError(t, srv.server.Stop(ctx), "TLS handshake write should have timed out before shutdown")
	})
}

type streamHandshakeWriteOnlyConn struct{ net.Conn }

func (*streamHandshakeWriteOnlyConn) Read([]byte) (int, error) { return 0, io.EOF }

func TestDNSStreamForcedStopClosesAcceptedConnections(t *testing.T) {
	for _, network := range []string{networkTCP, networkTCPTLS} {
		t.Run(network, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := startStreamTestServer(t, network, time.Hour, nil)
				require.NoError(t, srv.client.WriteMsg(new(dns.Msg).SetQuestion("stream.example.", dns.TypeA)))
				<-srv.entered
				synctest.Wait()
				ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer cancel()
				require.ErrorIs(t, srv.server.Stop(ctx), context.DeadlineExceeded)
				select {
				case <-srv.handled:
				case <-time.After(time.Second):
					t.Fatal("forced stop left an accepted connection blocked in Write")
				}
				synctest.Wait()
			})
		})
	}
}

func TestDNSStreamGracefulStopPreservesResponseAndTLSState(t *testing.T) {
	for _, network := range []string{networkTCP, networkTCPTLS} {
		t.Run(network, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				srv := startStreamTestServer(t, network, 0, release)
				query := new(dns.Msg).SetQuestion("stream.example.", dns.TypeA)
				require.NoError(t, srv.client.WriteMsg(query))
				clientID := <-srv.entered
				if network == networkTCPTLS {
					require.Equal(t, "stream", clientID)
				}
				stopped := make(chan error, 1)
				go func() { stopped <- srv.server.Stop(t.Context()) }()
				synctest.Wait()
				release <- struct{}{}
				response, err := srv.client.ReadMsg()
				require.NoError(t, err)
				require.Equal(t, query.Id, response.Id)
				require.Len(t, response.Answer, 1)
				require.NoError(t, <-stopped)
			})
		})
	}
}

func TestDNSStreamForcedStopInterruptsTLSCloseNotify(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := startStreamTestServer(t, networkTCPTLS, 0, nil)
		require.NoError(t, srv.client.WriteMsg(new(dns.Msg).SetQuestion("stream.example.", dns.TypeA)))
		_, err := srv.client.ReadMsg()
		require.NoError(t, err)
		<-srv.handled
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, srv.server.Stop(ctx), context.DeadlineExceeded)
		done := make(chan struct{})
		go func() {
			srv.server.dnsServeWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("forced stop left TLS close_notify blocked")
		}
	})
}

type streamTestServer struct {
	server  *Server
	client  *dns.Conn
	entered chan string
	handled chan struct{}
}

func startStreamTestServer(t *testing.T, network string, writeTimeout time.Duration, release <-chan struct{}) *streamTestServer {
	t.Helper()
	near, far := net.Pipe()
	rawClient := far
	t.Cleanup(func() { _ = rawClient.Close() })
	var tlsConfig *tls.Config
	if network == networkTCPTLS {
		cert, certErr := util.TLSGenerateSelfSignedCert([]string{"id-stream.example.test"})
		require.NoError(t, certErr)
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
		leaf, parseErr := x509.ParseCertificate(cert.Certificate[0])
		require.NoError(t, parseErr)
		roots := x509.NewCertPool()
		roots.AddCert(leaf)
		near = tls.Server(near, tlsConfig)
		far = tls.Client(far, &tls.Config{
			MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: "id-stream.example.test",
		})
	}
	dnsServer, err := createDNSServer(t.Context(), network, "unused", tlsConfig, listenerOptions{})
	require.NoError(t, err)
	if writeTimeout != 0 {
		dnsServer.WriteTimeout = writeTimeout
	}
	dnsServer.Listener = newDNSStreamListener(
		&streamTestListener{conn: near, closed: make(chan struct{})}, dnsServer.WriteTimeout,
	)
	result := &streamTestServer{
		server: &Server{
			cfg: &config.Config{Upstreams: config.Upstreams{Timeout: config.Duration(time.Second)}},
			queryResolver: resolver.NewCustomDNSResolver(config.CustomDNS{Mapping: config.CustomDNSMapping{
				"stream.example": {&dns.A{A: net.IPv4(192, 0, 2, 1)}},
			}}),
			dnsServers: []*dns.Server{dnsServer},
		},
		client:  &dns.Conn{Conn: far},
		entered: make(chan string, 2),
		handled: make(chan struct{}, 2),
	}
	dnsServer.Handler = dns.HandlerFunc(func(w dns.ResponseWriter, msg *dns.Msg) {
		_, request := newRequestFromDNS(t.Context(), w, msg)
		result.entered <- request.RequestClientID
		if release != nil {
			<-release
		}
		result.server.OnRequest(t.Context(), w, msg)
		result.handled <- struct{}{}
	})
	started := make(chan struct{})
	dnsServer.NotifyStartedFunc = func() { close(started) }
	errCh := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	result.server.dnsStartCancels = []context.CancelFunc{cancel}
	result.server.dnsServeWG.Go(func() { errCh <- retryServe(ctx, dnsServer) })
	<-started
	t.Cleanup(func() {
		_ = rawClient.Close()
		_ = result.server.Stop(context.Background())
		result.server.dnsServeWG.Wait()
		select {
		case serveErr := <-errCh:
			require.NoError(t, serveErr)
		default:
		}
	})

	return result
}

type streamTestListener struct {
	conn     net.Conn
	closed   chan struct{}
	once     sync.Once
	accepted bool
}

func (l *streamTestListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true

		return l.conn, nil
	}
	<-l.closed

	return nil, net.ErrClosed
}

func (l *streamTestListener) Close() error {
	closed := false
	l.once.Do(func() {
		closed = true
		close(l.closed)
	})
	if !closed {
		return net.ErrClosed
	}

	return nil
}

func (*streamTestListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}
