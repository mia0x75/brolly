package resolver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestUpstreamRefusedAddressFallsBack(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)

			return
		}
		query := new(dns.Msg)
		if err := query.Unpack(body); err != nil {
			t.Error(err)

			return
		}
		packed, err := new(dns.Msg).SetReply(query).Pack()
		if err != nil {
			t.Error(err)

			return
		}
		w.Header().Set("Content-Type", dnsContentType)
		_, _ = w.Write(packed)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	portNumber, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	cfg := newUpstreamConfig(config.Upstream{
		Net: config.NetProtocolHttps, Host: "upstream.invalid", Port: uint16(portNumber),
		IPs: []net.IP{net.ParseIP("127.0.0.2"), net.ParseIP("127.0.0.1")},
	}, config.Upstreams{Timeout: config.Duration(time.Second)})
	upstream := newUpstreamResolverUnchecked(cfg, &Bootstrap{})
	defer upstream.upstreamClient.Close()
	upstream.upstreamClient.(*httpUpstreamClient).client.Transport = server.Client().Transport
	response, err := upstream.Resolve(t.Context(), newRequest("host.example.", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.NotNil(t, response)
	require.EqualValues(t, 1, calls.Load())
}

func TestUpstreamRetryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		attempts int32
		cancel   bool
	}{
		{name: "timeout", err: &net.DNSError{IsTimeout: true}, attempts: int32(retryAttempts)},
		{name: "connection refused", err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, attempts: int32(retryAttempts)},
		{name: "connection reset", err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}, attempts: int32(retryAttempts)},
		{name: "cancelled", err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, attempts: 1, cancel: true},
		{name: "certificate", err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, attempts: 1},
		{name: "protocol", err: errors.New("invalid DNS response"), attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := newUpstreamConfig(config.Upstream{Net: config.NetProtocolHttps, Host: "127.0.0.1"},
				config.Upstreams{Timeout: config.Duration(time.Second)})
			upstream := newUpstreamResolverUnchecked(cfg, &Bootstrap{})
			defer upstream.upstreamClient.Close()
			var calls atomic.Int32
			upstream.upstreamClient.(*httpUpstreamClient).client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				calls.Add(1)
				if tc.cancel {
					cancel()
				}

				return nil, tc.err
			})
			_, err := upstream.Resolve(ctx, newRequest("host.example.", dns.Type(dns.TypeA)))
			require.Error(t, err)
			require.Equal(t, tc.attempts, calls.Load())
			require.ErrorContains(t, err, fmt.Sprintf("attempts=%d", tc.attempts))
		})
	}
}
