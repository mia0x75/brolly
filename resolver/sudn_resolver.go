package resolver

import (
	"context"
	"net"
	"strconv"
	"strings"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
)

const exampleDomain = "example.com."

const (
	loopbackV4ReverseName = "1.0.0.127.in-addr.arpa."
	loopbackV6ReverseName = "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa."
)

type sudnHandler = func(request *model.Request, cfg *config.SUDN) *model.Response

//nolint:gochecknoglobals
var (
	loopbackV4 = net.ParseIP(loopbackIPv4Str)
	loopbackV6 = net.IPv6loopback

	// See Wikipedia for an up-to-date reference:
	// https://en.wikipedia.org/wiki/Special-use_domain_name
	sudnHandlers = map[string]sudnHandler{
		// RFC 6303: reverse zones served locally by recursive resolvers.
		"0.in-addr.arpa.":               sudnNXDomain,
		"127.in-addr.arpa.":             sudnLocalhostPTR,
		"2.0.192.in-addr.arpa.":         sudnNXDomain,
		"100.51.198.in-addr.arpa.":      sudnNXDomain,
		"113.0.203.in-addr.arpa.":       sudnNXDomain,
		"255.255.255.255.in-addr.arpa.": sudnNXDomain,
		"0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.": sudnNXDomain,
		loopbackV6ReverseName:       sudnLocalhostPTR,
		"d.f.ip6.arpa.":             sudnNXDomain,
		"8.b.d.0.1.0.0.2.ip6.arpa.": sudnNXDomain,

		// RFC 6598
		// https://www.rfc-editor.org/rfc/rfc6598
		//
		// Section 4
		"64.100.in-addr.arpa.":  sudnNXDomain,
		"65.100.in-addr.arpa.":  sudnNXDomain,
		"66.100.in-addr.arpa.":  sudnNXDomain,
		"67.100.in-addr.arpa.":  sudnNXDomain,
		"68.100.in-addr.arpa.":  sudnNXDomain,
		"69.100.in-addr.arpa.":  sudnNXDomain,
		"70.100.in-addr.arpa.":  sudnNXDomain,
		"71.100.in-addr.arpa.":  sudnNXDomain,
		"72.100.in-addr.arpa.":  sudnNXDomain,
		"73.100.in-addr.arpa.":  sudnNXDomain,
		"74.100.in-addr.arpa.":  sudnNXDomain,
		"75.100.in-addr.arpa.":  sudnNXDomain,
		"76.100.in-addr.arpa.":  sudnNXDomain,
		"77.100.in-addr.arpa.":  sudnNXDomain,
		"78.100.in-addr.arpa.":  sudnNXDomain,
		"79.100.in-addr.arpa.":  sudnNXDomain,
		"80.100.in-addr.arpa.":  sudnNXDomain,
		"81.100.in-addr.arpa.":  sudnNXDomain,
		"82.100.in-addr.arpa.":  sudnNXDomain,
		"83.100.in-addr.arpa.":  sudnNXDomain,
		"84.100.in-addr.arpa.":  sudnNXDomain,
		"85.100.in-addr.arpa.":  sudnNXDomain,
		"86.100.in-addr.arpa.":  sudnNXDomain,
		"87.100.in-addr.arpa.":  sudnNXDomain,
		"88.100.in-addr.arpa.":  sudnNXDomain,
		"89.100.in-addr.arpa.":  sudnNXDomain,
		"90.100.in-addr.arpa.":  sudnNXDomain,
		"91.100.in-addr.arpa.":  sudnNXDomain,
		"92.100.in-addr.arpa.":  sudnNXDomain,
		"93.100.in-addr.arpa.":  sudnNXDomain,
		"94.100.in-addr.arpa.":  sudnNXDomain,
		"95.100.in-addr.arpa.":  sudnNXDomain,
		"96.100.in-addr.arpa.":  sudnNXDomain,
		"97.100.in-addr.arpa.":  sudnNXDomain,
		"98.100.in-addr.arpa.":  sudnNXDomain,
		"99.100.in-addr.arpa.":  sudnNXDomain,
		"100.100.in-addr.arpa.": sudnNXDomain,
		"101.100.in-addr.arpa.": sudnNXDomain,
		"102.100.in-addr.arpa.": sudnNXDomain,
		"103.100.in-addr.arpa.": sudnNXDomain,
		"104.100.in-addr.arpa.": sudnNXDomain,
		"105.100.in-addr.arpa.": sudnNXDomain,
		"106.100.in-addr.arpa.": sudnNXDomain,
		"107.100.in-addr.arpa.": sudnNXDomain,
		"108.100.in-addr.arpa.": sudnNXDomain,
		"109.100.in-addr.arpa.": sudnNXDomain,
		"110.100.in-addr.arpa.": sudnNXDomain,
		"111.100.in-addr.arpa.": sudnNXDomain,
		"112.100.in-addr.arpa.": sudnNXDomain,
		"113.100.in-addr.arpa.": sudnNXDomain,
		"114.100.in-addr.arpa.": sudnNXDomain,
		"115.100.in-addr.arpa.": sudnNXDomain,
		"116.100.in-addr.arpa.": sudnNXDomain,
		"117.100.in-addr.arpa.": sudnNXDomain,
		"118.100.in-addr.arpa.": sudnNXDomain,
		"119.100.in-addr.arpa.": sudnNXDomain,
		"120.100.in-addr.arpa.": sudnNXDomain,
		"121.100.in-addr.arpa.": sudnNXDomain,
		"122.100.in-addr.arpa.": sudnNXDomain,
		"123.100.in-addr.arpa.": sudnNXDomain,
		"124.100.in-addr.arpa.": sudnNXDomain,
		"125.100.in-addr.arpa.": sudnNXDomain,
		"126.100.in-addr.arpa.": sudnNXDomain,
		"127.100.in-addr.arpa.": sudnNXDomain,

		// RFC 6761
		// https://www.rfc-editor.org/rfc/rfc6761
		//
		// Section 6.1
		"10.in-addr.arpa.":      sudnNXDomain,
		"21.172.in-addr.arpa.":  sudnNXDomain,
		"26.172.in-addr.arpa.":  sudnNXDomain,
		"16.172.in-addr.arpa.":  sudnNXDomain,
		"22.172.in-addr.arpa.":  sudnNXDomain,
		"27.172.in-addr.arpa.":  sudnNXDomain,
		"17.172.in-addr.arpa.":  sudnNXDomain,
		"30.172.in-addr.arpa.":  sudnNXDomain,
		"28.172.in-addr.arpa.":  sudnNXDomain,
		"18.172.in-addr.arpa.":  sudnNXDomain,
		"23.172.in-addr.arpa.":  sudnNXDomain,
		"29.172.in-addr.arpa.":  sudnNXDomain,
		"19.172.in-addr.arpa.":  sudnNXDomain,
		"24.172.in-addr.arpa.":  sudnNXDomain,
		"31.172.in-addr.arpa.":  sudnNXDomain,
		"20.172.in-addr.arpa.":  sudnNXDomain,
		"25.172.in-addr.arpa.":  sudnNXDomain,
		"168.192.in-addr.arpa.": sudnNXDomain,
		// Section 6.2
		"test.": sudnNXDomain,
		// Section 6.3
		"localhost.": sudnLocalhost,
		// Section 6.4
		"invalid.": sudnNXDomain,
		// Section 6.5
		"example.":     nil,
		exampleDomain:  nil,
		"example.net.": nil,
		"example.org.": nil,

		// RFC 6762
		// https://www.rfc-editor.org/rfc/rfc6762
		//
		// mDNS is not implemented, so just return NXDOMAIN
		//
		// Section 3
		"local.": sudnNXDomain,
		// Section 12
		"254.169.in-addr.arpa.": sudnNXDomain, // also section 4
		"8.e.f.ip6.arpa.":       sudnNXDomain,
		"9.e.f.ip6.arpa.":       sudnNXDomain,
		"a.e.f.ip6.arpa.":       sudnNXDomain,
		"b.e.f.ip6.arpa.":       sudnNXDomain,
		// Appendix G
		"intranet.": sudnRFC6762AppendixG,
		"internal.": sudnRFC6762AppendixG,
		"private.":  sudnRFC6762AppendixG,
		"corp.":     sudnRFC6762AppendixG,
		"home.":     sudnRFC6762AppendixG,
		"lan.":      sudnRFC6762AppendixG,

		// RFC 7686
		// https://www.rfc-editor.org/rfc/rfc7686
		"onion.": sudnNXDomain,

		// RFC 8375
		// https://www.rfc-editor.org/rfc/rfc8375
		//
		// Section 4
		"home.arpa.": sudnLocallyServed("home.arpa."),

		// RFC 9665: local service discovery must not leak to public upstreams.
		"service.arpa.": sudnLocallyServed("service.arpa."),

		// RFC 9462 (Discovery of Designated Resolvers)
		// https://www.rfc-editor.org/rfc/rfc9462
		//
		// Sections 4, 6.1 and 6.4: brolly advertises no Designated Resolvers,
		// so reply NODATA across the whole zone and never forward upstream
		// (forwarded answers would fail the client's cert SAN check anyway
		// and let stub resolvers bypass brolly).
		"resolver.arpa.": sudnNoData,
	}
)

type SpecialUseDomainNamesResolver struct {
	NextResolver
	typed
	configurable[*config.SUDN]
}

func NewSpecialUseDomainNamesResolver(cfg config.SUDN) *SpecialUseDomainNamesResolver {
	return &SpecialUseDomainNamesResolver{
		typed:        withType("special_use_domains"),
		configurable: withConfig(&cfg),
	}
}

func (r *SpecialUseDomainNamesResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	if !r.cfg.Enable {
		return r.next.Resolve(ctx, request)
	}

	handler := r.handler(request)
	if handler != nil {
		resp := handler(request, r.cfg)
		if resp != nil {
			return resp, nil
		}
	}

	return r.next.Resolve(ctx, request)
}

func (r *SpecialUseDomainNamesResolver) handler(request *model.Request) sudnHandler {
	// DNS names are case-insensitive (RFC 4343); the sudnHandlers keys are lowercase
	_, handler, _ := searchDomainOrParent(sudnHandlers, strings.ToLower(request.Req.Question[0].Name))

	return handler
}

func newSUDNResponse(response *model.Request, rcode int) *model.Response {
	return newResponse(response, rcode, model.ResponseTypeSPECIAL, "Special-Use Domain Name")
}

func sudnNXDomain(request *model.Request, _ *config.SUDN) *model.Response {
	question := request.Req.Question[0]
	if zone, found := locallyServedReverseZone(question.Name); found {
		return answerLocallyServedReverse(request, zone)
	}

	return newSUDNResponse(request, dns.RcodeNameError)
}

func sudnNoData(request *model.Request, _ *config.SUDN) *model.Response {
	return newSUDNResponse(request, dns.RcodeSuccess)
}

func locallyServedReverseZone(name string) (string, bool) {
	name = strings.ToLower(dns.Fqdn(name))
	for offset := 0; offset < len(name); {
		candidate := name[offset:]
		switch candidate {
		case "0.in-addr.arpa.", "10.in-addr.arpa.", "127.in-addr.arpa.", "168.192.in-addr.arpa.",
			"254.169.in-addr.arpa.", "2.0.192.in-addr.arpa.", "100.51.198.in-addr.arpa.",
			"113.0.203.in-addr.arpa.", "255.255.255.255.in-addr.arpa.",
			"0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.",
			loopbackV6ReverseName, "d.f.ip6.arpa.", "8.b.d.0.1.0.0.2.ip6.arpa.",
			"8.e.f.ip6.arpa.", "9.e.f.ip6.arpa.", "a.e.f.ip6.arpa.", "b.e.f.ip6.arpa.":

			return candidate, true
		}

		for _, suffix := range []string{".172.in-addr.arpa.", ".100.in-addr.arpa."} {
			prefix, ok := strings.CutSuffix(candidate, suffix)
			if !ok {
				continue
			}
			number, err := strconv.Atoi(prefix)
			if err != nil || strconv.Itoa(number) != prefix ||
				(strings.HasSuffix(suffix, ".172.in-addr.arpa.") && (number < 16 || number > 31)) ||
				(strings.HasSuffix(suffix, ".100.in-addr.arpa.") && (number < 64 || number > 127)) {
				continue
			}

			return candidate, true
		}
		next, end := dns.NextLabel(name, offset)
		if end {
			break
		}
		offset = next
	}

	return "", false
}

func answerLocallyServedReverse(request *model.Request, zone string) *model.Response {
	question := request.Req.Question[0]
	isApex := strings.EqualFold(question.Name, zone)
	if isApex && question.Qtype == dns.TypeDS {
		return newSUDNResponse(request, dns.RcodeSuccess)
	}

	soa := util.CreateSOAForNegativeResponse(dns.Question{Name: zone}, sudnNegativeTTL)
	if isApex && (question.Qtype == dns.TypeSOA || question.Qtype == dns.TypeANY) {
		soa.Hdr.Name = question.Name
		response := newSUDNResponse(request, dns.RcodeSuccess)
		response.Res.Answer = []dns.RR{soa}

		return response
	}

	rcode := dns.RcodeNameError
	if isApex || request.HasLocalRecords {
		rcode = dns.RcodeSuccess
	}

	response := newSUDNResponse(request, rcode)
	response.Res.Ns = []dns.RR{soa}

	return response
}

func sudnLocalhost(request *model.Request, cfg *config.SUDN) *model.Response {
	q := request.Req.Question[0]

	var rr dns.RR

	switch q.Qtype {
	case dns.TypeA:
		rr = &dns.A{A: loopbackV4}
	case dns.TypeAAAA:
		rr = &dns.AAAA{AAAA: loopbackV6}
	default:
		return sudnNXDomain(request, cfg)
	}

	*rr.Header() = util.CreateHeader(q, 0)

	response := newSUDNResponse(request, dns.RcodeSuccess)
	response.Res.Answer = []dns.RR{rr}

	return response
}

// sudnLocalhostPTR answers the reverse zones of the loopback addresses (RFC
// 6303 Sections 4.2 and 4.3): the reverse names of the addresses of `localhost.`
// hold `PTR localhost.`, their parent names return NODATA, and other names are
// NXDOMAIN.
func sudnLocalhostPTR(request *model.Request, cfg *config.SUDN) *model.Response {
	q := request.Req.Question[0]
	if !dns.IsSubDomain(q.Name, loopbackV4ReverseName) && !dns.IsSubDomain(q.Name, loopbackV6ReverseName) {
		return sudnNXDomain(request, cfg)
	}

	zone, _ := locallyServedReverseZone(q.Name)
	isAddress := strings.EqualFold(q.Name, loopbackV4ReverseName) || strings.EqualFold(q.Name, loopbackV6ReverseName)
	if isAddress && (q.Qtype == dns.TypePTR || q.Qtype == dns.TypeANY) {
		response := newSUDNResponse(request, dns.RcodeSuccess)
		hdr := util.CreateHeader(q, 0)
		hdr.Rrtype = dns.TypePTR
		response.Res.Answer = []dns.RR{&dns.PTR{Hdr: hdr, Ptr: "localhost."}}

		return response
	}

	if dns.IsSubDomain(q.Name, loopbackV4ReverseName) || dns.IsSubDomain(q.Name, loopbackV6ReverseName) {
		request.HasLocalRecords = true
	}

	return answerLocallyServedReverse(request, zone)
}

func sudnRFC6762AppendixG(request *model.Request, cfg *config.SUDN) *model.Response {
	if !cfg.RFC6762AppendixG {
		return nil
	}

	return sudnNXDomain(request, cfg)
}

func sudnLocallyServed(zone string) sudnHandler {
	return func(request *model.Request, cfg *config.SUDN) *model.Response {
		question := request.Req.Question[0]
		if strings.EqualFold(question.Name, zone) && question.Qtype == dns.TypeDS {
			// Only the parent's proof for the zone's unsigned delegation is forwarded.
			return nil
		}

		return answerLocallyServedReverse(request, zone)
	}
}

const sudnNegativeTTL = 300
