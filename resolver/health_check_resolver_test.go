package resolver

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestProbeResolverPolicy(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		limited, http, loopback, answered bool
	}{
		{name: "unlimited remote", answered: true},
		{name: "unlimited HTTP", http: true, answered: true},
		{name: "limited DNS loopback", limited: true, loopback: true, answered: true},
		{name: "limited DNS remote", limited: true},
		{name: "limited HTTP loopback", limited: true, http: true, loopback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := newRequest(healthCheckName, dns.Type(dns.TypeA))
			request.ClientIP = net.ParseIP("192.0.2.1")
			if tc.loopback {
				request.ClientIP = net.IPv4(127, 0, 0, 1)
			}
			request.FromHTTP = tc.http
			next := new(mockResolver)
			next.On("Resolve", mock.Anything).Return(NoResponse, nil).Maybe()
			probe := NewProbeResolver(config.RateLimit{Enable: tc.limited})
			probe.Next(next)
			response, err := probe.Resolve(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, tc.answered, response != NoResponse)
		})
	}
}

func TestProbeResolverAllowsConfiguredAddress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("rateLimit:\n  enable: true\n  rate: 1\n  burst: 1\n  allowlist:\n    - 192.0.2.0/24\n"), 0o600))
	cfg, err := config.LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
	require.NoError(t, err)
	request := newRequest(healthCheckName, dns.Type(dns.TypeA))
	request.ClientIP = net.ParseIP("192.0.2.10")
	next := new(mockResolver)
	next.On("Resolve", mock.Anything).Return(NoResponse, nil).Maybe()
	probe := NewProbeResolver(cfg.RateLimit)
	probe.Next(next)

	response, err := probe.Resolve(t.Context(), request)
	require.NoError(t, err)
	require.NotSame(t, NoResponse, response)
	next.AssertNotCalled(t, "Resolve", mock.Anything)
}

func TestHealthCheckResolverAnswersWithoutDelegating(t *testing.T) {
	for _, name := range []string{"HeAlThChEcK.Brolly.", "nested.healthcheck.brolly."} {
		t.Run(name, func(t *testing.T) {
			request := newRequest(name, dns.Type(dns.TypeAAAA))
			request.Req.SetEdns0(1232, true)
			next := new(mockResolver)
			next.On("Resolve", mock.Anything).Return((*model.Response)(nil), nil).Maybe()
			resolver := NewHealthCheckResolver()
			resolver.Next(next)

			response, err := resolver.Resolve(context.Background(), request)
			require.NoError(t, err)
			require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
			require.Empty(t, response.Res.Answer)
			next.AssertNotCalled(t, "Resolve", mock.Anything)
		})
	}
}
