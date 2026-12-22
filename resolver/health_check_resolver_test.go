package resolver

import (
	"context"
	"testing"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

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
