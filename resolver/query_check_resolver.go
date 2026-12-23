package resolver

import (
	"context"
	"log/slog"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
)

// QueryCheckResolver refuses messages before resolvers that require one question.
type QueryCheckResolver struct {
	NextResolver
	typed
}

func NewQueryCheckResolver() *QueryCheckResolver {
	return &QueryCheckResolver{typed: withType("query_check")}
}

func (*QueryCheckResolver) IsEnabled() bool { return true }

func (*QueryCheckResolver) LogConfig(*slog.Logger) {}

func (r *QueryCheckResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	switch {
	case request.Req.Opcode != dns.OpcodeQuery:
		return model.NewResponseWithRcode(request, dns.RcodeNotImplemented,
			model.ResponseTypeCUSTOMDNS, "unsupported opcode"), nil
	case len(request.Req.Question) != 1:
		return model.NewResponseWithRcode(request, dns.RcodeFormatError,
			model.ResponseTypeCUSTOMDNS, "expected one question"), nil
	default:
		return r.next.Resolve(ctx, request)
	}
}
