package resolver

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"

	"github.com/miekg/dns"
	"github.com/quic-go/quic-go"
)

// quicUpstreamClient implements DNS-over-QUIC (RFC 9250) using QUIC transport.
// It maintains a persistent QUIC connection with 0-RTT session resumption support.
type quicUpstreamClient struct {
	tlsConfig  *tls.Config
	quicConfig *quic.Config

	mu           sync.Mutex
	conn         *quic.Conn
	packetConn   net.PacketConn
	addr         string
	packetDialer func(context.Context, string) (net.PacketConn, error)
	// generation prevents dials started before Close from repopulating the reusable client.
	generation uint64
}

func newQuicUpstreamClient(tlsConfig *tls.Config, cfg config.QUICConfig) *quicUpstreamClient {
	// Set ALPN for DoQ (RFC 9250 Section 4.3)
	tlsConfig.NextProtos = []string{"doq"}

	return &quicUpstreamClient{
		tlsConfig: tlsConfig,
		quicConfig: &quic.Config{
			// Allow0RTT enables TLS 1.3 0-RTT resumption for lower latency on reconnect.
			// DNS queries are idempotent so replay is safe; the privacy trade-off
			// (observer can replay to confirm queried domains) is accepted for
			// a local-network DNS proxy. See RFC 9250 §5.5.3.
			Allow0RTT:       true,
			MaxIdleTimeout:  cfg.MaxIdleTimeout.ToDuration(),
			KeepAlivePeriod: cfg.KeepAlivePeriod.ToDuration(),
		},
	}
}

func (r *quicUpstreamClient) fmtURL(ip net.IP, port uint16, _ string) string {
	return net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))
}

func (r *quicUpstreamClient) callExternal(
	ctx context.Context, msg *dns.Msg, upstreamURL string,
) (*dns.Msg, time.Duration, error) {
	start := time.Now()

	stream, release, err := r.openStream(ctx, upstreamURL)
	if err != nil {
		return nil, 0, err
	}
	defer release()

	// Ensure the stream read side is cancelled on any failure path
	defer stream.CancelRead(0)
	// A request owns its stream, while the connection may serve other requests.
	stopCancellation := context.AfterFunc(ctx, func() {
		stream.CancelRead(0)
		stream.CancelWrite(0)
	})
	defer stopCancellation()

	resp, err := r.exchangeDoQ(ctx, msg, stream)
	if err != nil {
		stream.CancelWrite(0)
		if ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}

		return nil, 0, fmt.Errorf("DoQ exchange with %s failed: %w", upstreamURL, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	return resp, time.Since(start), nil
}

// openStream opens a QUIC stream, handling 0-RTT rejection and stale connections.
func (r *quicUpstreamClient) openStream(
	ctx context.Context, upstreamURL string,
) (*quic.Stream, func(), error) {
	var streamErr error
	for range 2 {
		conn, release, err := r.getConnection(ctx, upstreamURL)
		if err != nil {
			return nil, nil, err
		}
		stream, err := conn.OpenStreamSync(ctx)
		if errors.Is(err, quic.Err0RTTRejected) && ctx.Err() == nil {
			// A rejected early stream can continue after the handshake without closing shared streams.
			var next *quic.Conn
			next, err = conn.NextConnection(ctx)
			if err == nil {
				stream, err = next.OpenStreamSync(ctx)
			}
		}
		if err == nil {
			return stream, release, nil
		}
		release()
		if ctx.Err() != nil {
			return nil, nil, fmt.Errorf("QUIC stream open to %s failed: %w", upstreamURL, ctx.Err())
		}
		r.resetConnection(conn)
		streamErr = err
	}

	return nil, nil, fmt.Errorf("QUIC stream open to %s failed: %w", upstreamURL, streamErr)
}

// exchangeDoQ performs a single DNS-over-QUIC exchange on a QUIC stream.
// Per RFC 9250 Section 4.2: each query is sent on a dedicated stream with
// a 2-byte length prefix followed by the DNS message. The message ID MUST
// be set to 0 for security (preventing correlation attacks).
func (r *quicUpstreamClient) exchangeDoQ(
	ctx context.Context, msg *dns.Msg, stream *quic.Stream,
) (*dns.Msg, error) {
	// Set stream deadline from context to prevent indefinite blocking
	if deadline, ok := ctx.Deadline(); ok {
		if err := stream.SetDeadline(deadline); err != nil {
			return nil, fmt.Errorf("can't set stream deadline: %w", err)
		}
	}

	packed, err := packWithID0(msg)
	if err != nil {
		return nil, err
	}

	size := len(packed)
	if size > math.MaxUint16 {
		return nil, fmt.Errorf("DNS message too large for DoQ: %d bytes", size)
	}

	// Write 2-byte length prefix + DNS message (RFC 9250 Section 4.2)
	buf := make([]byte, 2+size)
	binary.BigEndian.PutUint16(buf, uint16(size))
	copy(buf[2:], packed)

	if _, err = stream.Write(buf); err != nil {
		return nil, fmt.Errorf("can't write to QUIC stream: %w", err)
	}

	// Signal that we're done writing (half-close the send side)
	if err = stream.Close(); err != nil {
		return nil, fmt.Errorf("can't close QUIC stream send side: %w", err)
	}

	// Read 2-byte length prefix first, then exact response bytes
	var lenBuf [2]byte
	if _, err = io.ReadFull(stream, lenBuf[:]); err != nil {
		return nil, fmt.Errorf("can't read DoQ response length: %w", err)
	}

	respLen := binary.BigEndian.Uint16(lenBuf[:])

	respBuf := make([]byte, respLen)
	if _, err = io.ReadFull(stream, respBuf); err != nil {
		return nil, fmt.Errorf("can't read DoQ response body: %w", err)
	}

	return unpackReplyWithID0(respBuf, msg)
}

// getConnection returns an existing QUIC connection or creates a new one.
// Uses DialAddrEarly for 0-RTT support on reconnection.
func (r *quicUpstreamClient) getConnection(ctx context.Context, addr string) (*quic.Conn, func(), error) {
	r.mu.Lock()
	if conn, ok := r.reusableConnection(ctx, addr); ok {
		r.mu.Unlock()

		return conn, func() {}, nil
	}
	generation := r.generation
	r.mu.Unlock()

	conn, packetConn, err := r.dialConnection(ctx, addr)
	if err != nil {
		if packetConn != nil {
			_ = packetConn.Close()
		}

		return nil, nil, fmt.Errorf("QUIC dial failed: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if generation != r.generation {
		_ = conn.CloseWithError(0, "")
		if packetConn != nil {
			_ = packetConn.Close()
		}

		return nil, nil, fmt.Errorf("QUIC client closed during dial: %w", net.ErrClosed)
	}
	if r.conn != nil && r.conn.Context().Err() == nil {
		if r.addr == addr {
			_ = conn.CloseWithError(0, "")
			if packetConn != nil {
				_ = packetConn.Close()
			}

			return r.conn, func() {}, nil
		}
		// Keep other queries' streams alive while trying an alternate address.
		return conn, func() {
			_ = conn.CloseWithError(0, "")
			if packetConn != nil {
				_ = packetConn.Close()
			}
		}, nil
	}
	if r.conn != nil {
		_ = r.conn.CloseWithError(0, "")
	}
	if r.packetConn != nil {
		_ = r.packetConn.Close()
	}
	r.conn, r.packetConn, r.addr = conn, packetConn, addr

	return conn, func() {}, nil
}

func (r *quicUpstreamClient) reusableConnection(ctx context.Context, addr string) (*quic.Conn, bool) {
	if r.conn == nil {
		return nil, false
	}
	conn := r.conn
	select {
	case <-conn.Context().Done():
		if cause := context.Cause(conn.Context()); cause != nil { //nolint:contextcheck
			if logger := log.Log(); logger.Enabled(ctx, slog.LevelDebug) {
				logger.DebugContext(ctx, fmt.Sprintf("QUIC connection to %s closed: %v (%T)", addr, cause, cause))
			}
		}
		r.conn = nil
		if r.packetConn != nil {
			_ = r.packetConn.Close()
			r.packetConn = nil
		}

		return nil, false
	default:
		if r.addr == addr {
			return conn, true
		}
	}

	return nil, false
}

func (r *quicUpstreamClient) dialConnection(
	ctx context.Context, addr string,
) (*quic.Conn, net.PacketConn, error) {
	if r.packetDialer == nil {
		conn, err := quic.DialAddrEarly(ctx, addr, r.tlsConfig, r.quicConfig)

		return conn, nil, err
	}
	packetConn, err := r.packetDialer(ctx, addr)
	if err != nil {
		return nil, nil, err
	}
	remote, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		_ = packetConn.Close()

		return nil, nil, err
	}
	conn, err := quic.DialEarly(ctx, packetConn, remote, r.tlsConfig, r.quicConfig)
	if err != nil {
		_ = packetConn.Close()

		return nil, nil, err
	}

	return conn, packetConn, nil
}

// resetConnection closes the given stale connection only if it is still the active one.
// This prevents races where multiple goroutines reset different connections.
func (r *quicUpstreamClient) resetConnection(stale *quic.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.conn == stale {
		_ = r.conn.CloseWithError(0, "")
		r.conn = nil
		if r.packetConn != nil {
			_ = r.packetConn.Close()
			r.packetConn = nil
		}
	}
}

// Close closes the active QUIC connection gracefully.
// Implements io.Closer.
func (r *quicUpstreamClient) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.generation++

	var err error
	if r.conn != nil {
		err = r.conn.CloseWithError(0, "")
		r.conn = nil
	}
	if r.packetConn != nil {
		if closeErr := r.packetConn.Close(); err == nil {
			err = closeErr
		}
		r.packetConn = nil
	}

	return err
}
