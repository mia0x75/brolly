package dnssec

import (
	"context"

	"github.com/miekg/dns"
)

// answerTerminal follows owner names because upstreams need not order alias RRsets.
func answerTerminal(
	ctx context.Context, records []dns.RR, question dns.Question,
) (name string, complete bool, err error) {
	name = dns.CanonicalName(question.Name)
	// Index once so a long alias chain cannot repeatedly scan the entire answer.
	owners := make(map[string][]dns.RR, len(records))
	for _, rr := range records {
		if err := ctx.Err(); err != nil {
			return name, false, err
		}
		header := rr.Header()
		if header.Class == question.Qclass {
			owner := dns.CanonicalName(header.Name)
			owners[owner] = append(owners[owner], rr)
		}
	}
	seen := make(map[string]bool)
	for !seen[name] {
		if err := ctx.Err(); err != nil {
			return name, false, err
		}
		seen[name] = true
		target := ""
		for _, rr := range owners[name] {
			if rr.Header().Rrtype == question.Qtype {
				complete = true
			}
			if alias, ok := rr.(*dns.CNAME); ok && question.Qtype != dns.TypeCNAME {
				next := dns.CanonicalName(alias.Target)
				if target != "" && target != next {
					return name, false, bogus("the answer has conflicting CNAME targets")
				}
				target = next
			}
		}
		if target == "" {
			return name, complete, nil
		}
		if complete {
			return name, false, bogus("the answer has both a CNAME and the requested data")
		}
		name = target
	}

	return name, false, bogus("the answer has a cyclic CNAME chain")
}
