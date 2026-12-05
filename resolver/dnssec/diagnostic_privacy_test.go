package dnssec

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestValidationDiagnosticPrivacy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		privacy bool
	}{{"private", true}, {"plain", false}} {
		t.Run(tc.name, func(t *testing.T) {
			util.LogPrivacy.Store(tc.privacy)
			t.Cleanup(func() { util.LogPrivacy.Store(false) })
			logger, recorder := log.NewMockLogger()
			anchors, err := NewTrustAnchorStore(nil)
			require.NoError(t, err)
			upstream := &mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
				return nil, errors.New("lookup private-signer.example. failed")
			}}
			validator := NewValidator(t.Context(), anchors, logger, upstream, 1, 10, 150, 30, 3600)
			query := new(dns.Msg).SetQuestion("private-query.example.", dns.TypeA)
			response := new(dns.Msg).SetReply(query)
			answer, err := dns.NewRR("private-query.example. 60 IN A 192.0.2.1")
			require.NoError(t, err)
			response.Answer = []dns.RR{answer}
			validator.Validate(t.Context(), response, query.Question[0])
			output := strings.Join(recorder.Messages(), "\n")
			require.NotEmpty(t, output)
			if tc.privacy {
				require.NotContains(t, output, "private-query")
				require.NotContains(t, output, "private-signer")
			} else {
				require.Contains(t, output, "private-query.example.")
				require.Contains(t, output, "private-signer.example.")
			}
		})
	}
}
