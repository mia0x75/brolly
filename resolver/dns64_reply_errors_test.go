package resolver

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/hashicorp/go-multierror"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDNS64BindsAErrorReplies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		change  func(*dns.Msg)
		join    func(error, error) error
		matches bool
	}{
		{name: "direct", matches: true},
		{name: "wrapped", join: func(own, _ error) error { return fmt.Errorf("upstream: %w", own) }, matches: true},
		{name: "unrelated first", join: func(own, other error) error { return errors.Join(other, own) }, matches: true},
		{name: "nested multierror", join: func(own, other error) error {
			return fmt.Errorf("race: %w", errors.Join(other, multierror.Append(nil, other, fmt.Errorf("nested: %w", own))))
		}, matches: true},
		{name: "case folding", change: func(m *dns.Msg) { m.Question[0].Name = "HOST.EXAMPLE." }, matches: true},
		{name: "empty question", change: func(m *dns.Msg) { m.Question = nil }, matches: true},
		{name: "wrong ID", change: func(m *dns.Msg) { m.Id++ }},
		{name: "wrong name", change: func(m *dns.Msg) { m.Question[0].Name = "bootstrap.example." }},
		{name: "wrong type", change: func(m *dns.Msg) { m.Question[0].Qtype = dns.TypeAAAA }},
		{name: "wrong class", change: func(m *dns.Msg) { m.Question[0].Qclass = dns.ClassCHAOS }},
		{name: "extra question", change: func(m *dns.Msg) { m.Question = append(m.Question, m.Question[0]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)
			query.Id = 1234
			var failure *dns.Msg
			var returned error
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, request *model.Request) (*model.Response, error) {
				if request.Req.Question[0].Qtype == dns.TypeAAAA {
					return &model.Response{Res: new(dns.Msg).SetRcode(request.Req, dns.RcodeRefused)}, nil
				}
				failure = new(dns.Msg).SetRcode(request.Req, dns.RcodeServerFailure)
				failure.RecursionAvailable = true
				failure.SetEdns0(1232, false)
				util.SetEdns0Option(failure, &dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeNetworkError, ExtraText: "MOCK_FAILURE"})
				if tc.change != nil {
					tc.change(failure)
				}
				returned = &UpstreamServerError{Msg: failure}
				if tc.join != nil {
					other := failure.Copy()
					other.Question = []dns.Question{{Name: "bootstrap.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET}}
					returned = tc.join(returned, &UpstreamServerError{Msg: other})
				}

				return nil, returned
			}).Twice()
			response, err := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream).Resolve(t.Context(), &model.Request{Req: query})
			if !tc.matches {
				require.ErrorIs(t, err, returned)
				require.Nil(t, response)

				return
			}
			require.NoError(t, err)
			require.Equal(t, dns.RcodeServerFailure, response.Res.Rcode)
			require.Equal(t, query.Id, response.Res.Id)
			require.Equal(t, query.Question, response.Res.Question)
			require.True(t, response.Res.RecursionAvailable)
			require.Equal(t, "MOCK_FAILURE", util.GetEdns0Option[*dns.EDNS0_EDE](response.Res).ExtraText)
			before := failure.String()
			response.Res.Question[0].Name = "changed.example."
			util.GetEdns0Option[*dns.EDNS0_EDE](response.Res).ExtraText = "changed"
			require.Equal(t, before, failure.String())
			require.Equal(t, "host.example.", query.Question[0].Name)
		})
	}
}
