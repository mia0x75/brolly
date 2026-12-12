package resolver

import (
	"errors"
	"fmt"

	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
)

var errFailureReply = errors.New("the upstream answered")

func failureError(rcode int) error {
	return fmt.Errorf("%w %s", errFailureReply, util.RcodeName(rcode))
}

func isFailure(response *model.Response) bool {
	return response != nil && response.Res != nil && util.IsFailureRcode(response.Res.Rcode)
}

// Failure replies carry only the client's query, the response code and extended DNS errors.
func failureFor(query, reply *dns.Msg) *dns.Msg {
	failure := new(dns.Msg).SetRcode(query, reply.Rcode)
	opt := reply.IsEdns0()
	if opt == nil {
		return failure
	}

	var extendedErrors []dns.EDNS0
	for _, option := range opt.Option {
		if ede, ok := option.(*dns.EDNS0_EDE); ok {
			copied := *ede
			extendedErrors = append(extendedErrors, &copied)
		}
	}
	if len(extendedErrors) > 0 {
		failure.SetEdns0(ednsUDPSize, false)
		failure.IsEdns0().Option = extendedErrors
	}

	return failure
}
