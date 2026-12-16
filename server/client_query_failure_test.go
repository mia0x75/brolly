package server

import (
	"context"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestClientQueryFailureUsesOriginalQuestion(t *testing.T) {
	for _, mode := range []string{"transport error", "panic", "wrong reply"} {
		t.Run(mode, func(t *testing.T) {
			backend := NewMockChainedResolver(t)
			backend.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, request *model.Request) (*model.Response, error) {
					request.Req.Id++
					request.Req.Question[0].Name = "changed.example."
					request.Req.CheckingDisabled = false
					if mode == "panic" {
						panic("MOCK_FAILURE")
					}
					if mode == "wrong reply" {
						return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
					}

					return nil, context.DeadlineExceeded
				},
			)
			server := &Server{cfg: &config.Config{Upstreams: config.Upstreams{
				Timeout: config.Duration(time.Second),
			}}, queryResolver: backend}
			query := new(dns.Msg).SetQuestion("client.example.", dns.TypeA)
			query.Id = 4321
			query.CheckingDisabled = true
			response := clientQueryWireReply(t, server, query)
			require.Equal(t, dns.RcodeServerFailure, response.Rcode)
			require.Equal(t, query.Id, response.Id)
			require.Equal(t, query.Question, response.Question)
			require.Equal(t, query.CheckingDisabled, response.CheckingDisabled)
		})
	}
}
