package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/require"
)

type http3WriteDeadlineRecorder struct {
	*httptest.ResponseRecorder

	deadline time.Time
	err      error
}

func (w *http3WriteDeadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline

	return w.err
}

func TestHTTP3WriteDeadlineCoversFinalFlush(t *testing.T) {
	t.Parallel()
	called := false
	h3 := newHTTP3Server(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}), &tls.Config{MinVersion: tls.VersionTLS13})
	defer h3.Close()
	w := &http3WriteDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	h3.inner.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/dns-query", nil))
	require.True(t, called)
	require.Equal(t, http.StatusNoContent, w.Code)
	require.False(t, w.deadline.Before(before.Add(httpListenerTimeout)))
	require.False(t, w.deadline.After(time.Now().Add(httpListenerTimeout)))
}

func TestHTTP3WriteDeadlineFailureStopsHandler(t *testing.T) {
	t.Parallel()
	called := false
	h3 := newHTTP3Server(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}), &tls.Config{MinVersion: tls.VersionTLS13})
	defer h3.Close()
	w := &http3WriteDeadlineRecorder{ResponseRecorder: httptest.NewRecorder(), err: http.ErrNotSupported}
	h3.inner.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/dns-query", nil))
	require.False(t, called)
	require.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestHTTP3UnreadResponseExpires(t *testing.T) {
	t.Parallel()
	certificate := httptest.NewTLSServer(http.NotFoundHandler())
	defer certificate.Close()
	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer pc.Close()
	payload := bytes.Repeat([]byte{'x'}, 65535)
	writes := make(chan error, 2)
	h3 := newHTTP3Server(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, writeErr := w.Write(payload)
		writes <- writeErr
	}), newH3TLSConfig(certificate.TLS))
	defer h3.Close()
	serveDone := make(chan error, 1)
	go func() { serveDone <- h3.inner.Serve(pc) }()
	defer func() {
		_ = h3.Close()
		require.ErrorIs(t, <-serveDone, http.ErrServerClosed)
	}()
	transport := &http3.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true},
		QUICConfig: &quic.Config{
			InitialStreamReceiveWindow: 1024,
			MaxStreamReceiveWindow:     1024,
			KeepAlivePeriod:            100 * time.Millisecond,
		},
	}
	defer transport.Close()
	ctx, cancel := context.WithTimeout(t.Context(), httpListenerTimeout+5*time.Second)
	defer cancel()
	for _, readBody := range []bool{true, false} {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+pc.LocalAddr().String()+"/dns-query", nil)
		require.NoError(t, reqErr)
		resp, requestErr := transport.RoundTrip(req)
		require.NoError(t, requestErr)
		if readBody {
			body, readErr := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, readErr)
			require.Equal(t, payload, body)
			require.NoError(t, <-writes)

			continue
		}
		defer resp.Body.Close()
		select {
		case writeErr := <-writes:
			require.True(t, os.IsTimeout(writeErr), "unread response must end at its write deadline: %v", writeErr)
		case <-ctx.Done():
			t.Fatal("HTTP/3 response write outlived its deadline")
		}
	}
}

func TestHTTP3HeaderTimeoutMatchesHTTPListener(t *testing.T) {
	t.Parallel()
	h3 := newHTTP3Server(http.NotFoundHandler(), &tls.Config{MinVersion: tls.VersionTLS13})
	defer h3.Close()
	require.Positive(t, h3.inner.ReadHeaderTimeout)
	require.Equal(t, httpListenerTimeout, h3.inner.ReadHeaderTimeout)
}

func TestHTTP3IncompleteHeadersExpire(t *testing.T) {
	t.Parallel()
	certificate := httptest.NewTLSServer(http.NotFoundHandler())
	defer certificate.Close()
	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer pc.Close()
	handled := make(chan struct{}, 1)
	h3 := newHTTP3Server(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		handled <- struct{}{}
	}), newH3TLSConfig(certificate.TLS))
	if h3.inner.ReadHeaderTimeout > 0 {
		// Exercise the configured deadline without waiting for the full listener timeout.
		h3.inner.ReadHeaderTimeout = 50 * time.Millisecond
	}
	defer h3.Close()
	serveDone := make(chan error, 1)
	go func() { serveDone <- h3.inner.Serve(pc) }()
	defer func() {
		_ = h3.Close()
		require.ErrorIs(t, <-serveDone, http.ErrServerClosed)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(ctx, pc.LocalAddr().String(), &tls.Config{
		MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, NextProtos: []string{http3.NextProtoH3},
	}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.CloseWithError(0, "")) }()
	stream, err := conn.OpenStreamSync(ctx)
	require.NoError(t, err)
	// HEADERS declares an 8192-byte field section, but sends no fields or FIN.
	_, err = stream.Write([]byte{1, 0x60, 0})
	require.NoError(t, err)
	require.NoError(t, stream.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = io.Copy(io.Discard, stream)
	var reset *quic.StreamError
	require.ErrorAs(t, err, &reset, "incomplete headers must reset the stream before the test deadline")
	require.True(t, reset.Remote)
	require.Equal(t, quic.StreamErrorCode(http3.ErrCodeRequestIncomplete), reset.ErrorCode)
	select {
	case <-stream.Context().Done():
	case <-ctx.Done():
		t.Fatal("header timeout did not stop the client's sending direction")
	}
	require.NoError(t, conn.Context().Err(), "header timeout must preserve the connection")
	select {
	case <-handled:
		t.Fatal("incomplete headers reached the handler")
	default:
	}
}

func TestHTTP3IncompleteDoHBodyExpires(t *testing.T) {
	t.Parallel()
	certificate := httptest.NewTLSServer(http.NotFoundHandler())
	defer certificate.Close()
	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer pc.Close()
	srv := &Server{cfg: &config.Config{Blocking: config.Blocking{Loading: config.SourceLoading{Downloads: config.Downloader{ReadTimeout: config.Duration(50 * time.Millisecond)}}}}}
	finished := make(chan struct{})
	h3 := newHTTP3Server(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		srv.dohPostRequestHandler(w, r)
	}), newH3TLSConfig(certificate.TLS))
	defer h3.Close()
	serveDone := make(chan error, 1)
	go func() { serveDone <- h3.inner.Serve(pc) }()
	defer func() {
		_ = h3.Close()
		require.ErrorIs(t, <-serveDone, http.ErrServerClosed)
	}()
	transport := &http3.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}}
	defer transport.Close()
	ctx, cancel := context.WithTimeout(t.Context(), dohBodyReadTimeout+5*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+pc.LocalAddr().String()+"/dns-query", reader)
	require.NoError(t, err)
	req.Header.Set(contentTypeHeader, dnsContentType)
	result := make(chan struct{})
	go func() {
		defer close(result)
		resp, _ := transport.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
	}()
	_, err = writer.Write([]byte{0})
	require.NoError(t, err)
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("HTTP/3 body read outlived its deadline")
	}
	require.NoError(t, writer.Close())
	<-result
}

var _ = Describe("HTTP/3 helpers", func() {
	Describe("newH3TLSConfig", func() {
		var base *tls.Config

		BeforeEach(func() {
			base = &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{{}},
				NextProtos:   []string{"http/1.1"},
			}
		})

		It("enforces TLS 1.3", func() {
			out := newH3TLSConfig(base)
			Expect(out.MinVersion).To(Equal(uint16(tls.VersionTLS13)))
		})

		It("sets ALPN to h3", func() {
			out := newH3TLSConfig(base)
			Expect(out.NextProtos).To(ContainElement("h3"))
		})

		It("preserves certificates from the base config", func() {
			out := newH3TLSConfig(base)
			Expect(out.Certificates).To(HaveLen(1))
		})

		It("does not mutate the base config", func() {
			_ = newH3TLSConfig(base)
			Expect(base.MinVersion).To(Equal(uint16(tls.VersionTLS12)))
			Expect(base.NextProtos).To(Equal([]string{"http/1.1"}))
		})
	})
	Describe("newHTTP3Server", func() {
		It("returns a server named http3", func() {
			s := newHTTP3Server(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}), &tls.Config{MinVersion: tls.VersionTLS13})

			Expect(s).ShouldNot(BeNil())
			Expect(s.String()).To(Equal("http3"))
			Expect(s.inner.Handler).ShouldNot(BeNil())
			Expect(s.inner.TLSConfig).ShouldNot(BeNil())
		})

		It("Close is idempotent across repeated calls", func() {
			s := newHTTP3Server(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				&tls.Config{MinVersion: tls.VersionTLS13})

			Expect(s.Close()).Should(Succeed())
			Expect(s.Close()).Should(Succeed())
		})
	})

	Describe("newAltSvcMiddleware", func() {
		It("invokes the next handler", func() {
			h3 := newHTTP3Server(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				&tls.Config{MinVersion: tls.VersionTLS13})

			called := false
			wrapped := newAltSvcMiddleware(h3)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			}))

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/dns-query", nil)
			wrapped.ServeHTTP(rec, req)

			Expect(called).To(BeTrue())
			Expect(rec.Code).To(Equal(http.StatusOK))
		})

		It("does not error when the inner server has no listeners (Alt-Svc may be empty)", func() {
			h3 := newHTTP3Server(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				&tls.Config{MinVersion: tls.VersionTLS13})

			wrapped := newAltSvcMiddleware(h3)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/dns-query", nil)
			Expect(func() { wrapped.ServeHTTP(rec, req) }).ShouldNot(Panic())
		})

		It("populates the Alt-Svc header with h3= after Serve has bound a listener", func() {
			cert, err := util.TLSGenerateSelfSignedCert([]string{"localhost"})
			Expect(err).Should(Succeed())

			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			Expect(err).Should(Succeed())
			DeferCleanup(pc.Close)

			tlsCfg := newH3TLSConfig(&tls.Config{Certificates: []tls.Certificate{cert}})
			h3 := newHTTP3Server(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), tlsCfg)
			DeferCleanup(h3.Close)

			go func() { _ = h3.inner.Serve(pc) }()

			wrapped := newAltSvcMiddleware(h3)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			Eventually(func(g Gomega) {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				wrapped.ServeHTTP(rec, req)
				g.Expect(rec.Header().Get("Alt-Svc")).To(ContainSubstring("h3="))
			}, "2s", "20ms").Should(Succeed())
		})
	})

	Describe("newUDPPacketConns", func() {
		It("opens one UDP packet conn per address", func(ctx context.Context) {
			pcs, err := newUDPPacketConns(ctx, config.ListenConfig{"127.0.0.1:0", "127.0.0.1:0"})
			Expect(err).Should(Succeed())
			Expect(pcs).To(HaveLen(2))

			for _, pc := range pcs {
				addr, ok := pc.LocalAddr().(*net.UDPAddr)
				Expect(ok).To(BeTrue())
				Expect(addr.Port).ShouldNot(BeZero())
				_ = pc.Close()
			}
		})

		It("returns no conns for an empty address list", func(ctx context.Context) {
			pcs, err := newUDPPacketConns(ctx, config.ListenConfig{})
			Expect(err).Should(Succeed())
			Expect(pcs).To(BeEmpty())
		})

		It("returns a descriptive error for an invalid address", func(ctx context.Context) {
			_, err := newUDPPacketConns(ctx, config.ListenConfig{"not:a:valid:address"})
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("udp"))
		})
	})
})
