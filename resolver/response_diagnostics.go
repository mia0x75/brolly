package resolver

import (
	"slices"
	"strings"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
)

func upstreamFromReason(reason string) string {
	const prefix = "RESOLVED ("
	if !strings.HasPrefix(reason, prefix) || !strings.HasSuffix(reason, ")") {
		return ""
	}

	return strings.TrimSuffix(strings.TrimPrefix(reason, prefix), ")")
}

func responseUpstream(response *model.Response) string {
	if response.Diagnostics != nil && response.Diagnostics.Upstream != "" {
		return response.Diagnostics.Upstream
	}

	return upstreamFromReason(response.Reason)
}

func markUpstreamZeroIP(response *model.Response) bool {
	if response == nil || response.Res == nil ||
		(response.RType != model.ResponseTypeRESOLVED && response.RType != model.ResponseTypeCACHED &&
			response.RType != model.ResponseTypeCONDITIONAL) {
		return false
	}
	if response.Reason == model.ReasonUpstreamZeroIP {
		return true
	}
	if slices.ContainsFunc(response.Res.Answer, isUnspecifiedIPAnswer) {
		response.Reason = model.ReasonUpstreamZeroIP

		return true
	}

	return false
}

func isUnspecifiedIPAnswer(rr dns.RR) bool {
	switch answer := rr.(type) {
	case *dns.A:
		return answer.A.IsUnspecified()
	case *dns.AAAA:
		return answer.AAAA.IsUnspecified()
	default:
		return false
	}
}
