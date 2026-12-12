package util

import (
	"slices"

	"github.com/miekg/dns"
)

// IsNegativeResponse includes SOA-backed NODATA with an alias in the answer.
func IsNegativeResponse(msg *dns.Msg) bool {
	if msg.Rcode != dns.RcodeSuccess || len(msg.Answer) == 0 {
		return true
	}
	if len(msg.Question) > 0 {
		qtype := msg.Question[0].Qtype
		if qtype == dns.TypeANY || slices.ContainsFunc(msg.Answer, func(rr dns.RR) bool {
			return rr.Header().Rrtype == qtype
		}) {
			return false
		}
	}

	return slices.ContainsFunc(msg.Ns, func(rr dns.RR) bool {
		_, ok := rr.(*dns.SOA)

		return ok
	})
}
