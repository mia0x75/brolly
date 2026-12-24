package resolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/avast/retry-go/v4"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/proxy"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
)

const (
	dnsContentType       = "application/dns-message"
	upstreamResolverType = "upstream"
	retryAttempts        = 3
	sha256HashLength     = 32

	// connPoolMaxInFlight bounds the queries pipelined on one DoT connection; once
	// every connection to an address is this full, another one is opened. 200 is
	// Unbound's default for the same limit (max-reuse-tcp-queries).
	connPoolMaxInFlight = 200
	// connPoolIdleTimeout discards pooled connections idle longer than this,
	// before an upstream is likely to have closed them.
	connPoolIdleTimeout = 30 * time.Second
	// Probe idle DoH HTTP/2 connections and retire them promptly when their path fails.
	dohPingInterval = 5 * time.Second
	dohPingTimeout  = 2 * time.Second

	// upstreamUDPBufferFloor is the minimum EDNS0 UDP buffer (bytes) brolly advertises to plain-DNS
	// upstreams, independent of what the client requested. 1232 is the DNS-flag-day-2020 value: big
	// enough to carry most answers without truncation, small enough to avoid IP fragmentation. A
	// shared-cache miss can then fetch the full answer over UDP instead of falling back to TCP.
	upstreamUDPBufferFloor = 1232

	// transport names as understood by dns.Client.Net
	transportTCP = "tcp"
	transportUDP = "udp"

	tcpFallbackBudgetDivisor = 4
)

const queryPaddingBlockSize = 128

type upstreamConfig struct {
	config.Upstreams
	config.Upstream
}

func newUpstreamConfig(upstream config.Upstream, cfg config.Upstreams) upstreamConfig {
	return upstreamConfig{cfg, upstream}
}

func (c upstreamConfig) String() string {
	return c.Upstream.String()
}

// IsEnabled implements `config.Configurable`.
func (c upstreamConfig) IsEnabled() bool {
	return true
}

// LogConfig implements `config.Configurable`.
func (c upstreamConfig) LogConfig(logger *slog.Logger) {
	if len(c.CertificateFingerprints) > 0 {
		logger.Info(
			fmt.Sprint(c.Upstream),
			slog.Any("cert_pinning", true),
			slog.Any("pinned_hashes", len(c.CertificateFingerprints)),
		)
	} else {
		logger.Info(fmt.Sprint(c.Upstream))
	}
}

// UpstreamResolver sends request to external DNS server
type UpstreamResolver struct {
	typed
	configurable[upstreamConfig]

	upstreamClient upstreamClient
	bootstrap      *Bootstrap
}

type upstreamClient interface {
	io.Closer

	fmtURL(ip net.IP, port uint16, path string) string
	callExternal(
		ctx context.Context, msg *dns.Msg, upstreamURL string,
	) (response *dns.Msg, rtt time.Duration, err error)
}

type dnsUpstreamClient struct {
	tcpClient, udpClient *dns.Client
	dial                 func(context.Context, string, string) (net.Conn, error)
	// pool pipelines the DoT path's queries over persistent connections;
	// nil for the plain tcp+udp client, whose TCP leg is only a rare fallback
	// (truncation, question mismatch, UDP failure) and so does not benefit from
	// pooling.
	pool *connPool
}

type httpUpstreamClient struct {
	client    *http.Client
	host      string
	userAgent string
	upstream  string
}

// createCertificatePinningVerifier creates a certificate verifier that validates
// against provided SHA256 hashes from DNS stamp
func createCertificatePinningVerifier(
	pinnedHashes []config.CertificateFingerprint,
) func([][]byte, [][]*x509.Certificate) error {
	// Pre-filter hashes to only include valid SHA-256 hashes (32 bytes)
	validHashes := make([][]byte, 0, len(pinnedHashes))
	for _, h := range pinnedHashes {
		if len(h) == sha256HashLength {
			validHashes = append(validHashes, []byte(h))
		}
	}

	return func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
		// If no verified chains, fail
		if len(verifiedChains) == 0 {
			return errors.New("no verified certificate chains")
		}

		// Count total certificates for better error message
		certCount := 0

		// Check each certificate in the chain
		for _, chain := range verifiedChains {
			for _, cert := range chain {
				certCount++
				certHash := sha256.Sum256(cert.RawTBSCertificate)

				// Check if this certificate matches any pinned hash
				for _, pinnedHash := range validHashes {
					// Use constant-time comparison to prevent timing attacks
					if subtle.ConstantTimeCompare(certHash[:], pinnedHash) == 1 {
						// Match found! Certificate is pinned
						return nil
					}
				}
			}
		}

		// No matching certificate found in any chain
		return fmt.Errorf(
			"certificate pinning failed: checked %d certificates across %d chains, none matched %d pinned hashes "+
				"(server certificate may have rotated - try updating DNS stamp)",
			certCount, len(verifiedChains), len(validHashes),
		)
	}
}

func createUpstreamClient(cfg upstreamConfig) upstreamClient {
	tlsConfig := createUpstreamTLSConfig(cfg)
	switch cfg.Net {
	case config.NetProtocolHttps:
		return createHTTPUpstreamClient(cfg, tlsConfig)
	case config.NetProtocolTcpTls, config.NetProtocolTcp, config.NetProtocolTcpUdp:
		return createDNSUpstreamClient(cfg, tlsConfig)
	case config.NetProtocolQuic:
		return createQUICUpstreamClient(cfg, tlsConfig)
	default:
		panic(fmt.Sprintf("invalid protocol %s", cfg.Net))
	}
}

func createUpstreamTLSConfig(cfg upstreamConfig) *tls.Config {
	tlsConfig := tls.Config{
		ServerName: cfg.Host,
		MinVersion: tls.VersionTLS12,
	}

	// Use ProviderName from DNS stamp if available (stored in CommonName)
	if cfg.CommonName != "" {
		tlsConfig.ServerName = cfg.CommonName
	}

	// Add certificate pinning if hashes are provided from DNS stamp
	certPinning := len(cfg.CertificateFingerprints) > 0
	if certPinning {
		tlsConfig.VerifyPeerCertificate = createCertificatePinningVerifier(cfg.CertificateFingerprints) //nolint:gosec
	}

	// Enable TLS session resumption for all TLS-based protocols (DoH, DoT, DoQ) so
	// reconnections skip the full handshake. Not when a certificate is pinned: Go
	// does not call VerifyPeerCertificate (our pinning check) on resumed sessions,
	// so resumption would bypass the pin. (The plain tcp+udp client ignores tlsConfig.)
	if !certPinning {
		tlsConfig.ClientSessionCache = tls.NewLRUClientSessionCache(0)
	}

	return &tlsConfig
}

func createHTTPUpstreamClient(cfg upstreamConfig, tlsConfig *tls.Config) upstreamClient {
	transport := util.DefaultHTTPTransport()
	transport.TLSClientConfig = tlsConfig
	transport.Proxy = nil
	transport.TLSNextProto = nil
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: dohPingInterval, PingTimeout: dohPingTimeout}
	if cfg.Proxy != "" && cfg.Proxy != config.ProxyNone {
		// Keep upstream SNI and certificate pins off the proxy's TLS connection.
		transport.DialContext = upstreamProxyDialer(cfg, tlsConfig)
	}

	return &httpUpstreamClient{
		userAgent: cfg.UserAgent,
		upstream:  cfg.String(),
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: checkDoHRedirect,
		},
		host: dohHost(cfg.Host),
	}
}

func createDNSUpstreamClient(cfg upstreamConfig, tlsConfig *tls.Config) upstreamClient {
	client := &dnsUpstreamClient{tcpClient: &dns.Client{Net: transportTCP}}
	if cfg.Net == config.NetProtocolTcpTls {
		client.tcpClient.TLSConfig = tlsConfig
		client.tcpClient.Net = cfg.Net.String()
	}
	if cfg.Net == config.NetProtocolTcpUdp {
		client.udpClient = &dns.Client{Net: transportUDP}
	}
	if cfg.Proxy != "" && cfg.Proxy != config.ProxyNone {
		client.dial = upstreamProxyDialer(cfg, tlsConfig)
	} else if client.udpClient == nil {
		client.pool = newConnPool(client.tcpClient, connPoolMaxInFlight, connPoolIdleTimeout, cfg.Timeout.ToDuration())
	}

	return client
}

func createQUICUpstreamClient(cfg upstreamConfig, tlsConfig *tls.Config) upstreamClient {
	client := newQuicUpstreamClient(tlsConfig, cfg.QUIC)
	if cfg.Proxy != "" && cfg.Proxy != config.ProxyNone {
		profile := cfg.ProxyProfiles[cfg.Proxy].Reveal()
		client.packetDialer = func(ctx context.Context, address string) (net.PacketConn, error) {
			return proxy.DialPacketConn(ctx, profile)
		}
	}

	return client
}

func upstreamProxyDialer(
	cfg upstreamConfig, tlsConfig *tls.Config,
) func(context.Context, string, string) (net.Conn, error) {
	profile := cfg.ProxyProfiles[cfg.Proxy].Reveal()

	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if network == transportUDP {
			packetConn, err := proxy.DialPacketConn(ctx, profile)
			if err != nil {
				return nil, err
			}

			return proxy.ConnectPacketConn(packetConn, address)
		}

		conn, err := proxy.DialContext(ctx, profile, transportTCP, address)
		if err != nil || network != config.NetProtocolTcpTls.String() {
			return conn, err
		}
		tlsConn := tls.Client(conn, tlsConfig.Clone())
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()

			return nil, err
		}

		return tlsConn, nil
	}
}

func checkDoHRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return errors.New("DoH redirects must use HTTPS")
	}
	const maxRedirects = 10
	if len(via) >= maxRedirects {
		return errors.New("too many DoH redirects")
	}

	return nil
}

// dohHost returns the Host header for an upstream host: an IPv6 literal must be
// in brackets (RFC 9110 §7.2).
func dohHost(host string) string {
	if strings.ContainsRune(host, ':') {
		return "[" + host + "]"
	}

	return host
}

func (r *httpUpstreamClient) fmtURL(ip net.IP, port uint16, path string) string {
	return fmt.Sprintf("https://%s%s", net.JoinHostPort(ip.String(), strconv.Itoa(int(port))), path)
}

// Close releases idle keep-alive connections. Implements io.Closer.
func (r *httpUpstreamClient) Close() error {
	r.client.CloseIdleConnections()

	return nil
}

// dohMaxAttempts bounds how often a single DoH query is re-sent after failing on
// a reused keep-alive connection. Two attempts cover the common case — the pool
// held a dead connection, discard it and dial — and the third covers a stale
// connection that discarding the pool did not reach (see do).
const dohMaxAttempts = 3

// do sends the packed query to the upstream, retrying on a fresh connection when
// an attempt failed on a reused keep-alive connection.
//
// Public DoH resolvers close idle connections after a few seconds, and a
// connection closed while it sits in the client's keep-alive pool cannot be
// detected up front: the request is written into an already-closed socket and
// the read then fails without the query ever being served (`EOF` over HTTP/1.1,
// `unexpected EOF` over HTTP/2). net/http does not retry that itself — a POST
// with a body is not replayable, and http2 does not count an unexpected EOF as
// retryable — so without this the failure surfaces to the caller. This mirrors
// what connPool.exchange does for DoT: reuse never surfaces a spurious error.
//
// Discarding the idle connections usually leaves nothing stale for the retry to
// draw, but not always: a connection another in-flight query returns lands in
// the pool afterwards, and over HTTP/2 a stale connection still carrying streams
// is not idle, so it survives. A retry can therefore be stale in turn, which is
// why attempts are repeated up to dohMaxAttempts times rather than once.
//
// Only a failure on a reused connection is retried. A fresh connection that
// fails says the upstream itself is unhealthy, which is for the caller's retry
// and IP rotation to handle, as are timeouts and a cancelled context
// (see shouldRedial).
func (r *httpUpstreamClient) do(
	ctx context.Context, rawDNSMessage []byte, upstreamURL string,
) (*http.Response, error) {
	var (
		resp   *http.Response
		reused bool
		err    error
	)

	for attempt := range dohMaxAttempts {
		if attempt > 0 {
			// The upstream turned out to be closing pooled connections, so every
			// other idle connection to it is just as likely to be dead: discard them
			// all, or this attempt could draw a second stale connection.
			r.client.CloseIdleConnections()
		}

		resp, reused, err = r.attempt(ctx, rawDNSMessage, upstreamURL)
		if err == nil || !reused || !shouldRedial(ctx, err) {
			return resp, err
		}

		// Do only returns a response alongside an error when redirect handling
		// failed, but that response still holds a body we're about to drop.
		if resp != nil {
			_ = resp.Body.Close()
		}
	}

	return resp, err
}

// attempt performs a single DoH request, reporting whether it went out on a
// connection reused from the keep-alive pool.
func (r *httpUpstreamClient) attempt(
	ctx context.Context, rawDNSMessage []byte, upstreamURL string,
) (*http.Response, bool, error) {
	// atomic because httptrace makes no promise about which goroutine calls the hook.
	var reused atomic.Bool

	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
	})

	// The body is built per attempt: a retry cannot reuse the reader the failed
	// attempt already consumed.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(rawDNSMessage))
	if err != nil {
		return nil, false, fmt.Errorf("can't create the new request %w", util.RedactURLError(err))
	}

	req.Header.Set("User-Agent", r.userAgent)
	req.Header.Set("Content-Type", dnsContentType)
	req.Host = r.host

	resp, err := r.client.Do(req)

	return resp, reused.Load(), util.RedactURLError(err)
}

func (r *httpUpstreamClient) callExternal(
	ctx context.Context, msg *dns.Msg, upstreamURL string,
) (*dns.Msg, time.Duration, error) {
	start := time.Now()

	rawDNSMessage, err := packWithID0(msg)
	if err != nil {
		return nil, 0, err
	}

	httpResponse, err := r.do(ctx, rawDNSMessage, upstreamURL)
	if err != nil {
		return nil, 0, fmt.Errorf("can't perform https request: %w", err)
	}

	defer func() {
		// Drain body before closing to allow connection reuse, but no further than a DNS
		// message could be: a larger body is not worth reading to keep the connection
		// See: https://pkg.go.dev/net/http#Response.Body
		_, _ = io.CopyN(io.Discard, httpResponse.Body, dns.MaxMsgSize)
		if err := httpResponse.Body.Close(); err != nil {
			logger := log.SetPrefix(log.FromCtx(ctx), upstreamResolverType)
			logger.LogAttrs(ctx, slog.LevelError, "can't close response body "+err.Error(),
				slog.String(logFieldUpstream, r.upstream))
		}
	}()

	if httpResponse.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("http return code should be %d, but received %d", http.StatusOK, httpResponse.StatusCode)
	}

	contentType := httpResponse.Header.Get("Content-Type")
	if contentType != dnsContentType {
		return nil, 0, fmt.Errorf("http return content type should be '%s', but was '%s'",
			dnsContentType, contentType)
	}

	// A DNS message is at most dns.MaxMsgSize bytes; read one more to detect a larger body
	// instead of buffering whatever the upstream sends
	body, err := io.ReadAll(io.LimitReader(httpResponse.Body, dns.MaxMsgSize+1))
	if err != nil {
		return nil, 0, fmt.Errorf("can't read response body:  %w", err)
	}

	if len(body) > dns.MaxMsgSize {
		return nil, 0, fmt.Errorf("response body is larger than %d bytes", dns.MaxMsgSize)
	}

	response, err := unpackReplyWithID0(body, msg)
	if err != nil {
		return nil, 0, err
	}
	if ageHeader := httpResponse.Header.Get("Age"); ageHeader != "" {
		age, err := strconv.ParseUint(strings.TrimSpace(ageHeader), 10, 64)
		if err != nil {
			return nil, 0, fmt.Errorf("invalid HTTP Age header: %w", err)
		}
		subtractHTTPAge(response, age)
	}

	return response, time.Since(start), nil
}

func subtractHTTPAge(msg *dns.Msg, age uint64) {
	for _, section := range [][]dns.RR{msg.Answer, msg.Ns, msg.Extra} {
		for _, rr := range section {
			if rr.Header().Rrtype == dns.TypeOPT {
				continue
			}
			ttl := rr.Header().Ttl
			if age >= uint64(ttl) {
				rr.Header().Ttl = 0

				continue
			}
			rr.Header().Ttl -= uint32(age & math.MaxUint32)
		}
	}
}

// DoH and DoQ use a zero wire ID without changing the shared query.
func packWithID0(msg *dns.Msg) ([]byte, error) {
	packed, err := msg.Pack()
	if err != nil {
		return nil, fmt.Errorf("can't pack message: %w", err)
	}
	packed[0], packed[1] = 0, 0

	return packed, nil
}

func unpackReplyWithID0(packed []byte, query *dns.Msg) (*dns.Msg, error) {
	reply := new(dns.Msg)
	if err := reply.Unpack(packed); err != nil {
		return nil, fmt.Errorf("can't unpack message: %w", err)
	}
	if reply.Id != 0 {
		return nil, fmt.Errorf("upstream reply ID %d does not match the zero wire ID", reply.Id)
	}
	reply.Id = query.Id

	return reply, nil
}

func (r *dnsUpstreamClient) fmtURL(ip net.IP, port uint16, _ string) string {
	return net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))
}

// Close closes the connection pool's connections, if pooling is in use (the DoT
// path). Implements io.Closer.
func (r *dnsUpstreamClient) Close() error {
	if r.pool != nil {
		return r.pool.Close()
	}

	return nil
}

func (r *dnsUpstreamClient) callExternal(
	ctx context.Context, msg *dns.Msg, upstreamURL string,
) (response *dns.Msg, rtt time.Duration, err error) {
	if r.udpClient == nil {
		// Single connection-oriented client (DoT): reuse pooled connections when a
		// pool is configured, otherwise fall back to a one-shot exchange rather than
		// dereferencing a nil pool.
		var (
			resp *dns.Msg
			rtt  time.Duration
			err  error
		)

		if r.pool != nil {
			resp, rtt, err = r.pool.exchange(ctx, msg, upstreamURL)
		} else {
			resp, rtt, err = r.exchange(ctx, r.tcpClient, msg, upstreamURL)
		}

		if err != nil {
			return nil, 0, fmt.Errorf("TCP DNS exchange failed to %s: %w", upstreamURL, err)
		}

		return resp, rtt, nil
	}

	return r.exchangeUDPWithTCPFallback(ctx, msg, upstreamURL)
}

// exchange keeps each plain-DNS query private and interrupts canceled I/O.
func (r *dnsUpstreamClient) exchange(
	ctx context.Context, client *dns.Client, msg *dns.Msg, upstreamURL string,
) (*dns.Msg, time.Duration, error) {
	var conn *dns.Conn
	var err error
	if r.dial == nil {
		conn, err = client.DialContext(ctx, upstreamURL)
	} else {
		var rawConn net.Conn
		rawConn, err = r.dial(ctx, client.Net, upstreamURL)
		if err == nil {
			conn = &dns.Conn{Conn: rawConn}
		}
	}
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()

	// The DNS client applies deadlines but does not interrupt I/O on cancellation.
	stop := context.AfterFunc(ctx, func() {
		if ctx.Err() == context.Canceled {
			_ = conn.Close()
		}
	})
	defer stop()

	// Keep the wire ID private even when the downstream client chooses its ID.
	query := msg.Copy()
	query.Id = dns.Id()
	resp, rtt, err := client.ExchangeWithConnContext(ctx, query, conn)
	if resp != nil {
		resp.Id = msg.Id
	}
	if ctx.Err() == context.Canceled {
		return resp, rtt, context.Canceled
	}

	return resp, rtt, err
}

// exchangeUDPWithTCPFallback queries the upstream over UDP first and only re-queries over TCP when
// the UDP exchange failed (timeout, network error, SERVFAIL — e.g. UDP/53 blocked while TCP still
// works) or its answer can't be used as-is: it is truncated (TC bit) or its question section doesn't
// match the request. UDP serves the vast majority of queries, so this avoids opening a TCP
// connection — and paying its dial/handshake/goroutine cost — on the common path. The UDP query
// advertises an EDNS0 buffer floor (see udpRequestWithBufferFloor) so larger answers arrive over UDP
// rather than forcing the TCP fallback.
//
// Reserve a quarter of the remaining budget for TCP so a silently dropped UDP query cannot exhaust
// the shared deadline. Without a deadline, the UDP client's own timeout still bounds that stage.
func (r *dnsUpstreamClient) exchangeUDPWithTCPFallback(
	ctx context.Context, msg *dns.Msg, upstreamURL string,
) (*dns.Msg, time.Duration, error) {
	udpCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		udpCtx, cancel = context.WithTimeout(ctx, remaining-remaining/tcpFallbackBudgetDivisor)
	}
	resp, rtt, err := r.exchange(udpCtx, r.udpClient, udpRequestWithBufferFloor(msg), upstreamURL)
	if cancel != nil {
		cancel()
	}

	switch {
	case err != nil:
		// Hard UDP failure (timeout or network error): re-ask over TCP, which may still work
		// on networks where UDP/53 is blocked or dropped. On TCP failure, return the UDP result —
		// it's the primary transport, so its error is the more representative one.
		tcpResp, tcpRTT, tcpErr := r.exchange(ctx, r.tcpClient, msg, upstreamURL)
		if tcpErr != nil {
			return resp, rtt, err
		}

		resp, rtt = tcpResp, tcpRTT

	case !validUpstreamResponse(msg, resp):
		// Check the question before trusting flags or response codes.
		tcpResp, tcpRTT, tcpErr := r.exchange(ctx, r.tcpClient, msg, upstreamURL)
		if tcpErr != nil {
			return nil, 0, fmt.Errorf(
				"UDP response question section doesn't match the request and TCP fallback failed: %w", tcpErr,
			)
		}

		resp, rtt = tcpResp, tcpRTT

	case resp.Truncated:
		// Re-ask over TCP, which has no size limit. The original request is sent so we don't
		// advertise an EDNS0 buffer the client never asked for over the TCP hop.
		tcpResp, tcpRTT, tcpErr := r.exchange(ctx, r.tcpClient, msg, upstreamURL)
		if tcpErr == nil && validUpstreamResponse(msg, tcpResp) {
			resp, rtt = tcpResp, tcpRTT
		}
		// On TCP failure we keep the truncated UDP answer: it is a valid (partial) answer for the
		// right question, and the downstream `Server` sets the TC bit if it is too big for the
		// client's transport.

	case resp.Rcode == dns.RcodeServerFailure:
		// A server may fail over UDP only; keep its failure reply if TCP cannot answer.
		tcpResp, tcpRTT, tcpErr := r.exchange(ctx, r.tcpClient, msg, upstreamURL)
		if tcpErr == nil && validUpstreamResponse(msg, tcpResp) {
			resp, rtt = tcpResp, tcpRTT
		}
	}

	if ctx.Err() == context.Canceled {
		return nil, 0, context.Canceled
	}

	if msg.IsEdns0() == nil {
		// We may have advertised the EDNS0 buffer floor the client never asked for; don't leak the
		// resulting OPT record back to a client that didn't request EDNS0.
		util.RemoveEdns0Record(resp)
	}

	return resp, rtt, nil
}

// udpRequestWithBufferFloor returns the message to send to an upstream over UDP, ensuring it
// advertises an EDNS0 UDP buffer of at least upstreamUDPBufferFloor. If msg already advertises
// enough it is returned unchanged; otherwise a copy with a raised (or newly added) OPT is returned,
// so the caller's shared request — which also drives per-client response truncation in the Server —
// is never mutated.
func udpRequestWithBufferFloor(msg *dns.Msg) *dns.Msg {
	if opt := msg.IsEdns0(); opt != nil && opt.UDPSize() >= upstreamUDPBufferFloor {
		return msg
	}

	clone := msg.Copy()
	if opt := clone.IsEdns0(); opt != nil {
		// raise the existing OPT in place so its options and DO bit are kept
		opt.SetUDPSize(upstreamUDPBufferFloor)
	} else {
		clone.SetEdns0(upstreamUDPBufferFloor, false)
	}

	return clone
}

// responseMatchesRequest reports whether resp can be trusted as an answer to req: its question
// section must be empty — servers commonly omit it on error rcodes such as REFUSED — or contain the
// same questions, each with a matching type, class, and (case-insensitive) name. A question for
// something else indicates a buggy or confused upstream whose UDP answer can't be trusted, so the
// caller re-asks over TCP.
func responseMatchesRequest(req, resp *dns.Msg) bool {
	if len(resp.Question) == 0 {
		return true
	}

	if len(resp.Question) != len(req.Question) {
		return false
	}

	for i := range req.Question {
		q, rq := req.Question[i], resp.Question[i]
		if rq.Qtype != q.Qtype || rq.Qclass != q.Qclass || !strings.EqualFold(rq.Name, q.Name) {
			return false
		}
	}

	return true
}

func validUpstreamResponse(req, resp *dns.Msg) bool {
	// Unverified TSIG records must not enter the cache or disable client-side truncation.
	return resp != nil && resp.IsTsig() == nil && resp.Response && resp.Id == req.Id && resp.Opcode == req.Opcode &&
		(len(resp.Question) > 0 || util.IsFailureRcode(resp.Rcode)) && responseMatchesRequest(req, resp) &&
		upstreamECSMatches(req, resp)
}

func upstreamECSMatches(query, reply *dns.Msg) bool {
	sent := util.GetEdns0Option[*dns.EDNS0_SUBNET](query)
	if sent == nil {
		return true
	}
	if util.HasMultipleEdns0Options[*dns.EDNS0_SUBNET](reply) {
		return false
	}
	answered := util.GetEdns0Option[*dns.EDNS0_SUBNET](reply)
	if answered == nil {
		return true
	}
	if sent.Family != 0 && sent.Family != answered.Family {
		return false
	}
	if sent.SourceNetmask == 0 {
		return true
	}
	if sent.SourceNetmask != answered.SourceNetmask {
		return false
	}

	if sent.Family != ecsFamilyIPv4 && sent.Family != ecsFamilyIPv6 {
		return false
	}
	sentAddress, ok := netip.AddrFromSlice(sent.Address)
	if !ok {
		return false
	}
	answeredAddress, ok := netip.AddrFromSlice(answered.Address)
	if !ok {
		return false
	}
	if sent.Family == ecsFamilyIPv4 {
		sentAddress = sentAddress.Unmap()
		answeredAddress = answeredAddress.Unmap()
	}
	if sentAddress.IsUnspecified() {
		return true
	}
	sentSubnet, err := sentAddress.Prefix(int(sent.SourceNetmask))
	if err != nil {
		return false
	}

	answeredSubnet, err := answeredAddress.Prefix(int(answered.SourceNetmask))
	if err != nil {
		return false
	}

	return sentSubnet.Masked() == answeredSubnet.Masked()
}

// NewUpstreamResolver creates new resolver instance
func NewUpstreamResolver(
	ctx context.Context, cfg upstreamConfig, bootstrap *Bootstrap,
) (*UpstreamResolver, error) {
	r := newUpstreamResolverUnchecked(cfg, bootstrap)

	onErr := func(err error) {
		_, logger := r.log(ctx)

		logger.LogAttrs(ctx, slog.LevelWarn, "initial resolver test failed", slog.Any("error", err))
	}

	err := cfg.Init.Strategy.Do(ctx, r.testResolve, onErr)
	if err != nil {
		return nil, fmt.Errorf("upstream %s failed initialization test: %w", cfg.String(), err)
	}

	return r, nil
}

// newUpstreamResolverUnchecked creates new resolver instance without validating the upstream
func newUpstreamResolverUnchecked(cfg upstreamConfig, bootstrap *Bootstrap) *UpstreamResolver {
	upstreamClient := createUpstreamClient(cfg)

	return &UpstreamResolver{
		typed:        withType(upstreamResolverType, slog.String(logFieldUpstream, cfg.String())),
		configurable: withConfig(cfg),

		upstreamClient: upstreamClient,
		bootstrap:      bootstrap,
	}
}

func (r UpstreamResolver) String() string {
	return fmt.Sprintf("%s '%s'", r.Type(), r.cfg)
}

func (r UpstreamResolver) Upstream() config.Upstream {
	return r.cfg.Upstream
}

// testResolve sends a test query to verify the upstream is reachable and working
func (r *UpstreamResolver) testResolve(ctx context.Context) error {
	// example.com MUST always resolve. See SUDN resolver
	request := newRequest(exampleDomain, dns.Type(dns.TypeA))

	response, err := r.Resolve(ctx, request)
	// A local-zone upstream may refuse example.com while remaining functional.
	if err == nil && response.Res.Rcode == dns.RcodeServerFailure {
		err = failureError(response.Res.Rcode)
	}
	if err != nil {
		return fmt.Errorf("test query to example.com failed: %w", err)
	}

	return nil
}

func paddedQuery(msg *dns.Msg, sizeIgnored bool) *dns.Msg {
	query := msg.Copy()
	if query.IsEdns0() == nil {
		query.SetEdns0(upstreamUDPBufferFloor, false)
	}

	limit := dns.MaxMsgSize
	if !sizeIgnored {
		limit = dns.MinMsgSize
		if opt := query.IsEdns0(); opt != nil {
			limit = max(limit, int(opt.UDPSize()))
		}
	}
	util.PadEdns0(query, queryPaddingBlockSize, limit)

	return query
}

// Resolve calls external resolver
func (r *UpstreamResolver) Resolve(ctx context.Context, request *model.Request) (response *model.Response, err error) {
	ctx, logger := r.log(ctx)

	ips, err := r.bootstrap.UpstreamIPs(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve upstream IPs for %s: %w", r.cfg.String(), err)
	}

	ask := func(query *dns.Msg) (resp *dns.Msg, err error) {
		var ip net.IP
		var attempts int

		err = retry.Do(
			func() error {
				attempts++
				ip = ips.Current()
				upstreamURL := r.upstreamClient.fmtURL(ip, r.cfg.Port, r.cfg.Path)

				ctx, cancel := context.WithTimeout(ctx, r.cfg.Timeout.ToDuration())
				defer cancel()

				sent := query
				if r.cfg.Net != config.NetProtocolTcpUdp {
					sent = paddedQuery(query, r.cfg.Net != config.NetProtocolTcpTls)
				}
				sent = sentTo(sent, ip)

				response, rtt, err := r.upstreamClient.callExternal(ctx, sent, upstreamURL)
				if (err == nil || response != nil) && !validUpstreamResponse(sent, response) {
					return fmt.Errorf("upstream %s returned a response that does not match the request", r.cfg)
				}
				if err != nil {
					return fmt.Errorf("can't resolve request via upstream server %s (%s): %w", r.cfg, ip, err)
				}
				if request.Req.IsEdns0() == nil {
					util.RemoveEdns0Record(response)
				} else if util.GetEdns0Option[*dns.EDNS0_SUBNET](request.Req) == nil {
					util.RemoveEdns0OptionKeepRecord[*dns.EDNS0_SUBNET](response)
				}

				resp = response
				r.logResponse(ctx, logger, request, response, ip, rtt)

				return nil
			},
			retry.Context(ctx),
			retry.Attempts(retryAttempts),
			retry.DelayType(retry.FixedDelay),
			retry.Delay(1*time.Millisecond),
			retry.LastErrorOnly(true),
			retry.RetryIf(isRetryableUpstreamError),
			retry.OnRetry(func(n uint, err error) {
				if logger.Enabled(ctx, slog.LevelDebug) {
					logger.LogAttrs(ctx, slog.LevelDebug, fmt.Sprintf("%s, retrying...", err),
						slog.String("upstream_ip", ip.String()),
						slog.Any("question", util.LogQuestions(request.Req.Question)),
						slog.String("attempt", fmt.Sprintf("%d/%d", n+1, retryAttempts)))
				}

				ips.Next()
			}),
		)
		if err != nil {
			return nil, fmt.Errorf("upstream %s failed (attempts=%d): %w", r.cfg.String(), attempts, err)
		}

		return resp, nil
	}

	resp, err := ask(request.Req)

	// RFC 7871 §7.1.3: retry once without an address when the upstream refuses a non-zero subnet.
	if subnet := refusedSubnet(request.Req, resp); err == nil && subnet != nil {
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.LogAttrs(ctx, slog.LevelDebug, "client subnet refused, asking again with no address")
		}

		again := request.Req.Copy()
		util.GetEdns0Option[*dns.EDNS0_SUBNET](again).SourceNetmask = 0

		resp, err = ask(again)
		if err == nil {
			forSubnetAlone(resp, subnet)
		}
	}
	if err != nil {
		return nil, err
	}

	if util.IsFailureRcode(resp.Rcode) {
		resp = failureFor(request.Req, resp)
	}

	return newUpstreamResponse(request, attributed(resp), r.cfg.String()), nil
}

func newUpstreamResponse(request *model.Request, message *dns.Msg, name string) *model.Response {
	response := &model.Response{Res: message, Reason: "RESOLVED (" + name + ")"}
	zeroIP := markUpstreamZeroIP(response)
	if request.Diagnostics || zeroIP {
		response.SetUpstream(name)
	}

	return response
}

// Close releases this upstream's clients; bootstrap is shared and closed by its owner.
func (r *UpstreamResolver) Close() error {
	if r.upstreamClient == nil {
		return nil
	}

	return r.upstreamClient.Close()
}

func (r *UpstreamResolver) logResponse(
	ctx context.Context, logger *slog.Logger, request *model.Request, resp *dns.Msg, ip net.IP, rtt time.Duration,
) {
	if !logger.Enabled(ctx, slog.LevelDebug) {
		return
	}

	logger.LogAttrs(ctx, slog.LevelDebug, "received response from upstream",
		slog.Any(logFieldAnswer, util.LogAnswer(resp.Answer)),
		slog.String("return_code", dns.RcodeToString[resp.Rcode]),
		slog.String("upstream_ip", ip.String()),
		slog.Any(logFieldProtocol, request.Protocol),
		slog.Any("net", r.cfg.Net),
		slog.Int64("response_time_ms", rtt.Milliseconds()))
}

func isRetryableUpstreamError(err error) bool {
	var networkError *net.OpError

	return isTimeout(err) || errors.As(err, &networkError)
}

func isTimeout(err error) bool {
	var netErr net.Error

	return errors.As(err, &netErr) && netErr.Timeout()
}
