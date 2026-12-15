package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/proxy"
)

const (
	proxySchemeHTTP       = "http"
	proxySchemeHTTPS      = "https"
	socksVersion          = 5
	socksAssociateCommand = 3
)

// DialContext connects to address through a configured SOCKS5 or HTTP proxy.
func DialContext(ctx context.Context, rawURL, network, address string) (net.Conn, error) {
	profile, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("invalid proxy URL")
	}
	switch profile.Scheme {
	case "socks5":
		if profile.Port() == "" {
			profile.Host = net.JoinHostPort(profile.Hostname(), "1080")
		}
		dialer, err := proxy.FromURL(profile, &net.Dialer{})
		if err != nil {
			return nil, errors.New("invalid SOCKS5 proxy URL")
		}
		contextDialer, ok := dialer.(proxy.ContextDialer)
		if !ok {
			return nil, errors.New("SOCKS5 dialer does not support context")
		}

		return contextDialer.DialContext(ctx, network, address)
	case proxySchemeHTTP, proxySchemeHTTPS:
		return dialHTTPConnect(ctx, profile, network, address)
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", profile.Scheme)
	}
}

func dialHTTPConnect(ctx context.Context, profile *url.URL, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("HTTP CONNECT cannot proxy network %q", network)
	}
	proxyAddress := profile.Host
	if _, _, err := net.SplitHostPort(proxyAddress); err != nil {
		port := "80"
		if profile.Scheme == proxySchemeHTTPS {
			port = "443"
		}
		proxyAddress = net.JoinHostPort(profile.Hostname(), port)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxyAddress)
	if err != nil {
		return nil, err
	}
	if profile.Scheme == proxySchemeHTTPS {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: profile.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()

			return nil, err
		}
		conn = tlsConn
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	return connectHTTPProxy(ctx, conn, profile, address)
}

func connectHTTPProxy(ctx context.Context, conn net.Conn, profile *url.URL, address string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		_ = conn.Close()

		return nil, err
	}
	stopCancellation := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancellation()
	request, err := http.NewRequestWithContext(ctx, http.MethodConnect, "http://"+address, nil)
	if err != nil {
		_ = conn.Close()

		return nil, err
	}
	request.Host = address
	if profile.User != nil {
		password, _ := profile.User.Password()
		credentials := profile.User.Username() + ":" + password
		request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credentials)))
	}
	if err := request.Write(conn); err != nil {
		_ = conn.Close()

		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		_ = conn.Close()

		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		_ = conn.Close()
		_ = response.Body.Close()

		return nil, fmt.Errorf("HTTP proxy CONNECT returned status %d", response.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})

	return &bufferedConn{Conn: conn, reader: reader}, nil
}

type bufferedConn struct {
	net.Conn

	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// DialPacketConn opens a SOCKS5 UDP ASSOCIATE connection for DNS or DoQ.
func DialPacketConn(ctx context.Context, rawURL string) (net.PacketConn, error) {
	profile, err := url.Parse(rawURL)
	if err != nil || profile.Scheme != "socks5" || profile.Host == "" {
		return nil, errors.New("UDP ASSOCIATE requires a SOCKS5 proxy URL")
	}
	proxyAddress := profile.Host
	if _, _, err := net.SplitHostPort(proxyAddress); err != nil {
		proxyAddress = net.JoinHostPort(profile.Hostname(), "1080")
	}
	control, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxyAddress)
	if err != nil {
		return nil, err
	}
	stopCancellation := context.AfterFunc(ctx, func() { _ = control.Close() })
	defer stopCancellation()
	fail := func(err error) (net.PacketConn, error) {
		_ = control.Close()

		return nil, err
	}
	if err := socksHandshake(ctx, control, profile); err != nil {
		return fail(err)
	}
	relay, err := socksUDPAssociate(ctx, control)
	if err != nil {
		return fail(err)
	}
	if relay.IP.IsUnspecified() {
		peer, ok := control.RemoteAddr().(*net.TCPAddr)
		if !ok {
			return fail(errors.New("invalid SOCKS5 control address"))
		}
		relay.IP, relay.Zone = peer.IP, peer.Zone
	}
	localUDP, err := net.ListenUDP("udp", nil)
	if err != nil {
		return fail(err)
	}

	return &socksPacketConn{PacketConn: localUDP, relay: relay, control: control}, nil
}

func socksUDPAssociate(ctx context.Context, control net.Conn) (*net.UDPAddr, error) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = control.SetDeadline(deadline)
	}
	request := []byte{socksVersion, socksAssociateCommand, 0, socksAddressIPv4, 0, 0, 0, 0, 0, 0}
	if _, err := control.Write(request); err != nil {
		return nil, err
	}
	bound, err := readSocksAddress(ctx, control)
	if err != nil {
		return nil, err
	}
	_ = control.SetDeadline(time.Time{})

	return bound, nil
}

func socksHandshake(ctx context.Context, conn net.Conn, profile *url.URL) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	methods := []byte{0}
	if profile.User != nil {
		methods = append(methods, 2)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	greetingMessage := []byte{socksVersion, 1}
	if len(methods) == 2 {
		greetingMessage[1] = 2
	}
	if _, err := conn.Write(append(greetingMessage, methods...)); err != nil {
		return err
	}
	var greeting [2]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil {
		return err
	}
	if greeting[0] != socksVersion || greeting[1] == 0xff {
		return errors.New("SOCKS5 proxy rejected authentication methods")
	}
	switch greeting[1] {
	case 0:
		return nil
	case 2:
		if profile.User == nil {
			return errors.New("SOCKS5 proxy selected authentication that was not offered")
		}

		return socksUserPasswordAuth(conn, profile)
	default:
		return errors.New("SOCKS5 proxy selected an unsupported authentication method")
	}
}

func socksUserPasswordAuth(conn net.Conn, profile *url.URL) error {
	password, _ := profile.User.Password()
	username := profile.User.Username()
	userLen, passLen := len(username), len(password)
	if userLen > 255 || passLen > 255 {
		return errors.New("SOCKS5 credentials exceed protocol limits")
	}
	const maxAuthSize = 3 + 2*255 // Version, two lengths and two fields of up to 255 bytes each.
	auth := make([]byte, 2, maxAuthSize)
	auth[0] = 1
	auth[1] = byte(userLen)
	auth = append(auth, username...)
	auth = append(auth, byte(passLen))
	auth = append(auth, password...)
	if _, err := conn.Write(auth); err != nil {
		return err
	}
	var result [2]byte
	if _, err := io.ReadFull(conn, result[:]); err != nil {
		return err
	}
	if result[0] != 1 || result[1] != 0 {
		return errors.New("SOCKS5 authentication failed")
	}

	return nil
}
