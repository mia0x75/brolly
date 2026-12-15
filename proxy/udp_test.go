package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDialPacketConnUsesSocksUDPAssociate(t *testing.T) {
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	require.NoError(t, err)
	defer udp.Close()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	go serveSocksUDPRelay(listener, udp)

	proxyAddress := listener.Addr().String()
	proxyURL := "socks5://" + proxyAddress
	packetConn, err := DialPacketConn(t.Context(), proxyURL)
	require.NoError(t, err)
	defer packetConn.Close()

	target := &net.UDPAddr{IP: net.ParseIP("192.0.2.53"), Port: 53}
	_, err = packetConn.WriteTo(make([]byte, 65535), target)
	require.ErrorContains(t, err, "exceeds UDP payload limit")
	require.NoError(t, packetConn.SetDeadline(time.Now().Add(time.Second)))
	n, err := packetConn.WriteTo([]byte("dns-query"), target)
	require.NoError(t, err)
	require.Equal(t, len("dns-query"), n)

	buffer := make([]byte, 128)
	n, from, err := packetConn.ReadFrom(buffer)
	require.NoError(t, err)
	require.Equal(t, "dns-query", string(buffer[:n]))
	require.Equal(t, target, from)
}

func serveSocksUDPRelay(listener net.Listener, relay *net.UDPConn) {
	control, err := listener.Accept()
	if err != nil {
		return
	}
	defer control.Close()
	var greeting [3]byte
	if _, err := io.ReadFull(control, greeting[:]); err != nil {
		return
	}
	_, _ = control.Write([]byte{5, 0})
	request := make([]byte, 10)
	if _, err := io.ReadFull(control, request); err != nil {
		return
	}
	addr := relay.LocalAddr().(*net.UDPAddr)
	response := []byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(response[8:], uint16(addr.Port))
	_, _ = control.Write(response)

	buffer := make([]byte, 2048)
	n, client, err := relay.ReadFromUDP(buffer)
	if err != nil || n < 10 {
		return
	}
	_, offset, err := parseSocksUDPAddr(buffer[:n], 3)
	if err != nil {
		return
	}
	reply := append([]byte{0, 0, 0}, buffer[3:offset]...)
	reply = append(reply, buffer[offset:n]...)
	_, _ = relay.WriteToUDP(reply, client)
}

func TestParseSocksUDPDomainAddress(t *testing.T) {
	packet := []byte{3, 11, 'd', 'n', 's', '.', 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0x03, 0x55}
	address, offset, err := parseSocksUDPAddr(packet, 0)
	require.NoError(t, err)
	udpAddress, ok := address.(*net.UDPAddr)
	require.True(t, ok)
	require.Equal(t, "dns.example:853", net.JoinHostPort("dns.example", strconv.Itoa(udpAddress.Port)))
	require.Equal(t, len(packet), offset)
}

func TestReadSocksRelayDomainAddress(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		_, _ = server.Write([]byte{5, 0, 0, 3, 9, 'l', 'o', 'c', 'a', 'l', 'h', 'o', 's', 't', 0x04, 0x35})
	}()

	address, err := readSocksAddress(t.Context(), client)
	require.NoError(t, err)
	require.True(t, address.IP.IsLoopback())
	require.Equal(t, 1077, address.Port)
}

func TestDialPacketConnCancelsUDPAssociate(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	requestReceived := make(chan struct{})
	controlClosed := make(chan struct{})
	go func() {
		control, err := listener.Accept()
		if err != nil {
			return
		}
		defer control.Close()
		var greeting [3]byte
		if _, err := io.ReadFull(control, greeting[:]); err != nil {
			return
		}
		_, _ = control.Write([]byte{5, 0})
		var request [10]byte
		if _, err := io.ReadFull(control, request[:]); err != nil {
			return
		}
		close(requestReceived)
		var one [1]byte
		_, _ = control.Read(one[:])
		close(controlClosed)
	}()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := DialPacketConn(ctx, "socks5://"+listener.Addr().String())
		result <- err
	}()
	<-requestReceived
	cancel()
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("UDP ASSOCIATE did not stop after context cancellation")
	}
	select {
	case <-controlClosed:
	case <-time.After(time.Second):
		t.Fatal("canceled SOCKS5 control connection remained open")
	}
}

func TestSocksHandshakeRejectsInvalidContext(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, socksHandshake(ctx, client, &url.URL{Scheme: "socks5", Host: "proxy"}))
}

func TestDialContextCancelsHTTPConnectHandshake(t *testing.T) {
	connected := make(chan struct{})
	connections := make(chan net.Conn, 1)
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacker := w.(http.Hijacker)
		connection, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer connection.Close()
		connections <- connection
		close(connected)
		var one [1]byte
		_, _ = connection.Read(one[:])
	}))
	defer proxyServer.Close()

	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		conn, err := DialContext(ctx, proxyServer.URL, "tcp", "dns.example:853")
		if conn != nil {
			_ = conn.Close()
		}
		result <- err
	}()
	<-connected
	cancel()
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(time.Second):
		_ = (<-connections).Close()
		t.Fatal("HTTP CONNECT did not stop after context cancellation")
	}
}

func TestSocksHandshakeRejectsUnrequestedAuthentication(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		var greeting [3]byte
		_, _ = io.ReadFull(server, greeting[:])
		_, _ = server.Write([]byte{5, 2})
	}()
	require.Error(t, socksHandshake(t.Context(), client, &url.URL{Scheme: "socks5", Host: "proxy"}))
}

func TestDialContextUsesHTTPConnect(t *testing.T) {
	type connectRequest struct {
		method string
		host   string
		auth   string
		err    error
	}
	requests := make(chan connectRequest, 1)
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := connectRequest{method: r.Method, host: r.Host, auth: r.Header.Get("Proxy-Authorization")}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			request.err = errors.New("response writer does not support hijacking")
			requests <- request

			return
		}
		connection, _, err := hijacker.Hijack()
		request.err = err
		requests <- request
		if err != nil {
			return
		}
		defer connection.Close()
		_, _ = io.WriteString(connection, "HTTP/1.1 200 Connection Established\r\n\r\nhello")
	}))
	defer proxyServer.Close()

	proxyURL := strings.Replace(proxyServer.URL, "http://", "http://user:MOCK_TOKEN@", 1)
	conn, err := DialContext(t.Context(), proxyURL, "tcp", "dns.example:853")
	require.NoError(t, err)
	defer conn.Close()
	request := <-requests
	require.NoError(t, request.err)
	require.Equal(t, http.MethodConnect, request.method)
	require.Equal(t, "dns.example:853", request.host)
	require.Equal(t, "Basic dXNlcjpNT0NLX1RPS0VO", request.auth)
	buffer := make([]byte, 5)
	_, err = io.ReadFull(conn, buffer)
	require.NoError(t, err)
	require.Equal(t, "hello", string(buffer))
}
