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
	// closed is set by Close: the client dials no new connection and retries
	// no query after that.
	closed bool
}

// errQUICClientClosed is returned for queries after Close.
var errQUICClientClosed = errors.New("QUIC upstream client closed")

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

	resp, err := r.exchange(ctx, msg, upstreamURL, false)

	// A connection closed by Close isn't lost: its queries fail and aren't sent
	// again.
	var lost *quicConnLostError
	if errors.As(err, &lost) && ctx.Err() == nil && !r.isClosed() {
		// The connection died under the query, for example because the server
		// lost its state and answered with a stateless reset. The query got no
		// answer, so send it once more on a new connection. DNS queries are
		// idempotent, as already assumed for 0-RTT above. The retry waits for
		// the handshake instead of using 0-RTT: the new connection may be with
		// an instance that rejects the session ticket.
		if logger := log.Log(); logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf(
				"QUIC connection to %s lost, retrying on a new connection: %v", upstreamURL, err,
			))
		}

		resp, err = r.exchange(ctx, msg, upstreamURL, true)
	}

	if err != nil {
		return nil, 0, err
	}

	return resp, time.Since(start), nil
}

// exchange sends one query on the current connection, dialling one if needed.
// With afterHandshake, the query isn't sent as 0-RTT data. A connection that
// closed under the query is reported as *quicConnLostError. A connection on
// which the server stayed silent for several round trips, without even
// acknowledging the query, is replaced.
func (r *quicUpstreamClient) exchange(
	ctx context.Context, msg *dns.Msg, upstreamURL string, afterHandshake bool,
) (*dns.Msg, error) {
	conn, release, err := r.getConnection(ctx, upstreamURL)
	if err != nil {
		return nil, fmt.Errorf("QUIC connection to %s failed: %w", upstreamURL, err)
	}

	if afterHandshake {
		if err := awaitHandshake(ctx, conn, upstreamURL); err != nil {
			release()

			return nil, err
		}
	}

	stream, conn, release, err := r.openStream(ctx, conn, release, upstreamURL, afterHandshake)
	if err != nil {
		return nil, err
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

	// Packets received so far. If none arrive while the query waits, the
	// server has not even acknowledged it.
	received := conn.ConnectionStats().PacketsReceived
	start := time.Now()

	resp, err := r.exchangeDoQ(ctx, msg, stream)
	if err == nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return resp, nil
	}

	stream.CancelWrite(0)
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}

	switch {
	case conn.Context().Err() != nil || isQUICConnClosedError(err):
		// The connection itself is gone, not just this query.
		r.resetConnection(conn)

		err = &quicConnLostError{err: err}
	case isTimeout(err) && quicSilentSince(conn, received, start):
		// Not a single packet from the server for several round trips, not even
		// an ACK: it has lost the connection without telling us, as a server does
		// that restarted and sends no stateless resets. quic-go would keep the
		// connection until its idle timeout, and every query until then would
		// time out too. Replace it now, so the next attempt uses a new one.
		if logger := log.Log(); logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf(
				"no packets from %s during the query, replacing the QUIC connection", upstreamURL,
			))
		}

		r.resetConnection(conn)
	}

	return nil, fmt.Errorf("DoQ exchange with %s failed: %w", upstreamURL, err)
}

// quicConnLostError marks a query that failed because its connection closed.
type quicConnLostError struct{ err error }

func (e *quicConnLostError) Error() string { return e.err.Error() }
func (e *quicConnLostError) Unwrap() error { return e.err }

const (
	// quicSilentRTTs is how many round trips a query must wait without a single
	// packet from the server before its connection counts as lost.
	quicSilentRTTs = 3
	// quicSilentMinWait is the least it must wait, for connections without an
	// RTT estimate yet.
	quicSilentMinWait = 100 * time.Millisecond
)

// quicSilentSince reports whether the server sent no packet on conn since
// start, when the count was received, and whether that was long enough for an
// ACK to arrive. A query whose dial used up most of the timeout may have had
// less than a round trip left, which says nothing about the connection.
func quicSilentSince(conn *quic.Conn, received uint64, start time.Time) bool {
	stats := conn.ConnectionStats()

	return stats.PacketsReceived == received &&
		time.Since(start) >= max(quicSilentRTTs*stats.SmoothedRTT, quicSilentMinWait)
}

// isQUICConnClosedError reports whether err says the whole connection closed:
// a stateless reset, an idle timeout, or a close by either side. A local close
// counts too: resetConnection closes a dead connection under the queries still
// on it, and quic-go fails their streams before it cancels the context.
func isQUICConnClosedError(err error) bool {
	var (
		reset  *quic.StatelessResetError
		idle   *quic.IdleTimeoutError
		appErr *quic.ApplicationError
		trErr  *quic.TransportError
	)

	return errors.As(err, &reset) || errors.As(err, &idle) ||
		errors.As(err, &appErr) || errors.As(err, &trErr)
}

// awaitHandshake waits until conn can't send 0-RTT data anymore: its handshake
// completed, or it closed, which the caller's attempt to open a stream finds.
func awaitHandshake(ctx context.Context, conn *quic.Conn, upstreamURL string) error {
	select {
	case <-conn.HandshakeComplete():
	case <-conn.Context().Done():
	case <-ctx.Done():
		return fmt.Errorf("QUIC handshake with %s: %w", upstreamURL, context.Cause(ctx))
	}

	return nil
}

// openStream opens a QUIC stream, handling 0-RTT rejection and stale connections.
// It returns the connection the stream belongs to, which differs from conn
// after a reconnect. With afterHandshake, a new connection isn't used before
// its handshake completed, so nothing goes out as 0-RTT data.
func (r *quicUpstreamClient) openStream(
	ctx context.Context, conn *quic.Conn, release func(), upstreamURL string, afterHandshake bool,
) (*quic.Stream, *quic.Conn, func(), error) {
	stream, err := conn.OpenStreamSync(ctx)
	if err == nil {
		return stream, conn, release, nil
	}

	if ctx.Err() != nil {
		// The caller gave up before a stream was open. That says nothing about
		// the connection, which other queries may be using: keep it, and report
		// the caller's error rather than whatever OpenStreamSync returned.
		release()

		return nil, nil, nil, fmt.Errorf("QUIC stream open to %s failed: %w", upstreamURL, ctx.Err())
	}

	conn, release, err = r.recoverConnection(ctx, conn, release, upstreamURL, afterHandshake, err)
	if err != nil {
		return nil, nil, nil, err
	}

	stream, err = conn.OpenStreamSync(ctx)
	if err != nil {
		release()

		return nil, nil, nil, fmt.Errorf("QUIC stream open to %s failed: %w", upstreamURL, err)
	}

	return stream, conn, release, nil
}

// recoverConnection returns the connection to open the stream on after
// opening one on conn failed with openErr.
func (r *quicUpstreamClient) recoverConnection(
	ctx context.Context, conn *quic.Conn, release func(), upstreamURL string, afterHandshake bool, openErr error,
) (*quic.Conn, func(), error) {
	if errors.Is(openErr, quic.Err0RTTRejected) {
		// Server rejected 0-RTT, but the connection is transitioning to 1-RTT.
		// NextConnection waits for handshake completion and re-enables streams.
		// Do NOT reset the connection — it is still alive.
		next, err := conn.NextConnection(ctx)
		if err != nil {
			release()

			return nil, nil, fmt.Errorf("QUIC handshake after 0-RTT rejection failed: %w", err)
		}

		return next, release, nil
	}

	// Connection may be stale, reset and retry once.
	// resetConnection is safe against races: it only closes the specific
	// connection we got, so concurrent goroutines won't double-reset.
	release()
	r.resetConnection(conn)

	next, nextRelease, err := r.getConnection(ctx, upstreamURL)
	if err != nil {
		return nil, nil, fmt.Errorf("QUIC reconnection to %s failed: %w", upstreamURL, err)
	}

	if afterHandshake {
		if err := awaitHandshake(ctx, next, upstreamURL); err != nil {
			nextRelease()

			return nil, nil, err
		}
	}

	return next, nextRelease, nil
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
	if r.closed {
		r.mu.Unlock()

		return nil, nil, errQUICClientClosed
	}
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

// isClosed reports whether Close was called.
func (r *quicUpstreamClient) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.closed
}

// Close closes the active QUIC connection gracefully. Queries still on it fail
// and are not sent again, and later queries fail without dialling.
// Implements io.Closer.
func (r *quicUpstreamClient) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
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
