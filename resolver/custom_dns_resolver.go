package resolver

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/mia0x75/brolly/log"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
)

type createAnswerFunc func(question dns.Question, ip net.IP, ttl uint32) (dns.RR, error)

// extractIPFromRecord extracts the IP address from A or AAAA records, returns nil for other types
func extractIPFromRecord(entry dns.RR) net.IP {
	switch v := entry.(type) {
	case *dns.A:
		return v.A
	case *dns.AAAA:
		return v.AAAA
	}

	return nil
}

// CustomDNSResolver resolves passed domain name to ip address defined in domain-IP map
type CustomDNSResolver struct {
	configurable[*config.CustomDNS]
	NextResolver
	typed

	createAnswerFromQuestion createAnswerFunc
	mapping                  config.CustomDNSMapping
	reverseAddresses         map[string][]string
	localNames               map[string]struct{}
	clients                  clientIndex[*customDNSView]
}

// customDNSView holds one client's overrides and the PTR index of its effective records.
type customDNSView struct {
	mapping          config.CustomDNSMapping
	reverseAddresses map[string][]string
	localNames       map[string]struct{}
}

// NewCustomDNSResolver creates new resolver instance
func NewCustomDNSResolver(cfg config.CustomDNS) *CustomDNSResolver {
	dnsRecords := mappingRecords(cfg.Mapping, cfg.CustomTTL.SecondsU32())
	zoneRecords := make(config.CustomDNSMapping, len(cfg.Zone.RRs))
	for url, entries := range cfg.Zone.RRs {
		url = util.ExtractDomainOnly(url)
		zoneRecords[url] = append(zoneRecords[url], entries...)
	}
	maps.Copy(dnsRecords, zoneRecords)

	clients := make(map[string]*customDNSView, len(cfg.ClientMapping))
	for key, mapping := range cfg.ClientMapping {
		view := newCustomDNSView(mappingRecords(mapping, cfg.CustomTTL.SecondsU32()), dnsRecords, cfg.Rewrite)
		// Invalid and duplicate identifiers are rejected during configuration loading.
		ids, _ := config.ParseClientIdentifiers(key)
		for _, id := range ids {
			clients[id] = view
		}
	}

	return &CustomDNSResolver{
		configurable: withConfig(&cfg),
		typed:        withType("custom_dns"),

		createAnswerFromQuestion: util.CreateAnswerFromQuestion,
		mapping:                  dnsRecords,
		reverseAddresses:         reverseIndex(dnsRecords),
		localNames:               customDNSLocalNames(dnsRecords, cfg.Rewrite),
		clients:                  newClientIndex(clients),
	}
}

func mappingRecords(mapping config.CustomDNSMapping, ttl uint32) config.CustomDNSMapping {
	// Capacity hint only: adding another mapping's length could overflow.
	records := make(config.CustomDNSMapping, len(mapping))
	for url, entries := range mapping {
		url = util.ExtractDomainOnly(url)
		records[url] = entries

		for _, entry := range entries {
			entry.Header().Ttl = ttl
		}
	}

	return records
}

func newCustomDNSView(client, global config.CustomDNSMapping, rewrite map[string]string) *customDNSView {
	visible := make(config.CustomDNSMapping, len(global))
	maps.Copy(visible, global)
	maps.Copy(visible, client)

	return &customDNSView{
		mapping:          client,
		reverseAddresses: reverseIndex(visible),
		localNames:       customDNSLocalNames(visible, rewrite),
	}
}

func customDNSLocalNames(records config.CustomDNSMapping, rewrites map[string]string) map[string]struct{} {
	names := make(map[string]struct{}, len(records))
	for name, entries := range records {
		addNameAndAncestors(names, name)
		for _, entry := range entries {
			if ip := extractIPFromRecord(entry); ip != nil {
				reverse, err := dns.ReverseAddr(ip.String())
				if err == nil {
					if _, locallyServed := locallyServedReverseZone(reverse); locallyServed {
						addNameAndAncestors(names, reverse)
					}
				}
			}
		}
	}

	for key, target := range rewrites {
		key, target = util.ExtractDomainOnly(key), util.ExtractDomainOnly(target)
		for name := range records {
			if name == target {
				addNameAndAncestors(names, key)

				continue
			}
			prefix, ok := strings.CutSuffix(name, "."+target)
			if target == "" {
				prefix, ok = name, name != "."
			}
			if ok && prefix != "" {
				addNameAndAncestors(names, prefix+"."+key)
			}
		}
	}

	return names
}

func addNameAndAncestors(names map[string]struct{}, name string) {
	name = util.ExtractDomainOnly(name)
	if !dns.IsSubDomain("arpa.", dns.Fqdn(name)) {
		return
	}
	for len(name) > 0 {
		if name == "arpa" {
			return
		}
		names[name] = struct{}{}
		i, end := dns.NextLabel(name, 0)
		if end {
			return
		}
		name = name[i:]
	}
}

func addArpaAncestors(names map[string]struct{}, name string) {
	name = util.ExtractDomainOnly(name)
	if !dns.IsSubDomain("arpa.", dns.Fqdn(name)) {
		return
	}
	offset, end := dns.NextLabel(name, 0)
	if end {
		return
	}
	name = name[offset:]
	for len(name) > 0 && name != "arpa" {
		names[name] = struct{}{}
		offset, end = dns.NextLabel(name, 0)
		if end {
			return
		}
		name = name[offset:]
	}
}

func (r *CustomDNSResolver) markLocalName(request *model.Request, view *customDNSView) {
	localNames := r.localNames
	if view != nil {
		localNames = view.localNames
	}
	if _, found := localNames[util.ExtractDomain(request.Req.Question[0])]; found {
		request.HasLocalRecords = true
	}
}

func reverseIndex(records config.CustomDNSMapping) map[string][]string {
	reverse := make(map[string][]string, len(records))

	for url, entries := range records {
		for _, entry := range entries {
			if ip := extractIPFromRecord(entry); ip != nil {
				r, _ := dns.ReverseAddr(ip.String())
				reverse[r] = append(reverse[r], url)
			}
		}
	}
	for _, names := range reverse {
		slices.Sort(names)
	}

	return reverse
}

func (r *CustomDNSResolver) clientView(request *model.Request) *customDNSView {
	if len(r.cfg.ClientMapping) == 0 {
		return nil
	}
	view, _ := r.clients.mostSpecific(request.ClientNames, request.ClientIP)

	return view
}

func isSupportedType(ip net.IP, question dns.Question) bool {
	return (ip.To4() != nil && question.Qtype == dns.TypeA) ||
		(strings.Contains(ip.String(), ":") && question.Qtype == dns.TypeAAAA)
}

// LookupReverse returns the domain names mapped to the given IP by the custom DNS
// configuration, consulting only in-memory data (no network I/O). Returns nil if there is no match.
// Client naming uses only global records to avoid depending on client-view selection.
func (r *CustomDNSResolver) LookupReverse(ip net.IP) []string {
	arpa, err := dns.ReverseAddr(ip.String())
	if err != nil {
		return nil
	}

	urls := r.reverseAddresses[arpa]
	if len(urls) == 0 {
		return nil
	}

	// return a copy so callers can't mutate the internal mapping
	names := make([]string, len(urls))
	copy(names, urls)

	return names
}

func (r *CustomDNSResolver) handleReverseDNS(request *model.Request, view *customDNSView) *model.Response {
	question := request.Req.Question[0]
	if question.Qtype == dns.TypePTR {
		reverseAddresses := r.reverseAddresses
		if view != nil {
			reverseAddresses = view.reverseAddresses
		}

		// reverseAddresses is keyed by dns.ReverseAddr output, which is lower case:
		// DNS names are case insensitive, so normalize before looking up.
		urls, found := reverseAddresses[strings.ToLower(question.Name)]
		if found {
			answers := make([]dns.RR, 0, len(urls))
			for _, url := range urls {
				h := util.CreateHeader(question, r.cfg.CustomTTL.SecondsU32())
				ptr := new(dns.PTR)
				ptr.Ptr = dns.Fqdn(url)
				ptr.Hdr = h
				answers = append(answers, ptr)
			}

			return model.NewResponseWithAnswers(request, answers, model.ResponseTypeCUSTOMDNS, "CUSTOM DNS")
		}
	}

	return nil
}

// processRequest resolves a query in the chosen client view (nil uses global records). It reports
// whether the mapping handled the query at all; when it did not, the caller
// continues down the chain itself, so that it can restore a rewritten request
// first.
func (r *CustomDNSResolver) processRequest(
	ctx context.Context,
	logger *slog.Logger,
	request *model.Request,
	view *customDNSView,
	resolvedCnames []string,
) (handled bool, response *model.Response, err error) {
	question := request.Req.Question[0]
	domain := util.ExtractDomain(question)

	for len(domain) > 0 {
		if err := ctx.Err(); err != nil {
			return true, nil, fmt.Errorf("context cancelled during custom DNS resolution: %w", err)
		}

		entries, found := r.entriesFor(view, domain)

		if found {
			request.HasLocalRecords = true
			response, err = r.processEntries(ctx, logger, request, view, resolvedCnames, entries)
			if err != nil || isFailure(response) {
				return true, response, err
			}

			hasAnswers := len(response.Res.Answer) > 0
			if hasAnswers && logger.Enabled(ctx, slog.LevelDebug) {
				logger.LogAttrs(
					ctx,
					slog.LevelDebug,
					"returning custom dns entry",
					slog.Any(logFieldAnswer, util.LogAnswer(response.Res.Answer)),
					slog.Any(logFieldDomain, util.Obfuscated(domain)),
				)
			}
			if hasAnswers {
				return true, response, nil
			}

			// Mapping exists for this domain, but for another type
			if !r.cfg.FilterUnmappedTypes {
				// go to next resolver
				break
			}

			// return NOERROR/NODATA with an SOA record in the authority section (RFC 2308),
			// so caching resolvers know how long to cache the negative result
			nodata := model.NewResponseWithReason(request, model.ResponseTypeCUSTOMDNS, "CUSTOM DNS")
			soa := util.CreateSOAForNegativeResponse(question, r.cfg.CustomTTL.SecondsU32())
			nodata.Res.Ns = []dns.RR{soa}

			return true, nodata, nil
		}

		if i, end := dns.NextLabel(domain, 0); !end {
			domain = domain[i:]
		} else {
			break
		}
	}

	return false, nil, nil
}

// A client override replaces every global record type for exactly the same name.
func (r *CustomDNSResolver) entriesFor(view *customDNSView, domain string) (config.CustomDNSEntries, bool) {
	if view != nil {
		if entries, found := view.mapping[domain]; found {
			return entries, true
		}
	}
	entries, found := r.mapping[domain]

	return entries, found
}

func (r *CustomDNSResolver) processEntries(
	ctx context.Context, logger *slog.Logger, request *model.Request, view *customDNSView,
	resolvedCnames []string, entries config.CustomDNSEntries,
) (*model.Response, error) {
	question := request.Req.Question[0]
	response := model.NewResponseWithReason(request, model.ResponseTypeCUSTOMDNS, "CUSTOM DNS")
	for _, entry := range entries {
		if cname, ok := entry.(*dns.CNAME); ok {
			return r.processCNAME(ctx, logger, request, view, *cname, resolvedCnames, question, cname.Hdr.Ttl)
		}
		result, err := r.processDNSEntry(ctx, logger, question, entry)
		if err != nil {
			return nil, err
		}
		response.Res.Answer = append(response.Res.Answer, result...)
	}

	return response, nil
}

func (r *CustomDNSResolver) processDNSEntry(
	ctx context.Context,
	logger *slog.Logger,
	question dns.Question,
	entry dns.RR,
) ([]dns.RR, error) {
	switch v := entry.(type) {
	case *dns.A:
		return r.processIP(v.A, question, v.Header().Ttl)
	case *dns.AAAA:
		return r.processIP(v.AAAA, question, v.Header().Ttl)
	case *dns.TXT:
		return r.processTXT(v.Txt, question, v.Header().Ttl)
	case *dns.SRV:
		return r.processSRV(*v, question, v.Header().Ttl)
	case *dns.HTTPS:
		return processServiceBinding(v, dns.TypeHTTPS, question), nil
	case *dns.SVCB:
		return processServiceBinding(v, dns.TypeSVCB, question), nil
	}

	// A zone can legitimately contain record types brolly does not serve (SOA, NS,
	// MX, CAA, RRSIG, ...). They are simply not answered here: failing the whole
	// query would also break the supported records defined for the same name.
	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.LogAttrs(
			ctx,
			slog.LevelDebug,
			"ignoring custom DNS entry with unsupported type",
			slog.String("rr_type", fmt.Sprintf("%T", entry)),
		)
	}

	return nil, nil
}

// Resolve uses internal mapping to resolve the query
func (r *CustomDNSResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	ctx, logger := r.log(ctx)

	view := r.clientView(request)
	r.markLocalName(request, view)
	reverseResp := r.handleReverseDNS(request, view)
	if reverseResp != nil {
		return reverseResp, nil
	}

	// Apply domain rewrites if configured
	original := request.Req
	rewritten, originalNames := rewriteRequest(ctx, logger, original, r.cfg.Rewrite)
	if rewritten != nil {
		request.Req = rewritten
	}

	handled, response, err := r.processRequest(ctx, logger, request, view, nil)

	// Revert the request before it leaves this resolver: the rewritten name is
	// meant for the mapping, not for the rest of the chain.
	request.Req = original

	if !handled {
		logger.LogAttrs(ctx, log.LevelTrace, "go to next resolver", slog.Any("next_resolver", Name(r.next)))

		return r.next.Resolve(ctx, request)
	}

	// The mapping failed or had nothing for this query: ask the rest of the
	// chain, using the original name (`fallbackUpstream`).
	if shouldFallbackUpstream(ctx, &r.cfg.RewriterConfig, response, err) {
		logger.LogAttrs(ctx, log.LevelTrace, "fallback to next resolver", slog.Any("next_resolver", Name(r.next)))

		return r.next.Resolve(ctx, request)
	}

	if err != nil {
		return response, err
	}

	// Revert rewrites in the response
	if rewritten != nil && response != NoResponse && response.Res != nil {
		revertRewritesInResponse(response.Res, originalNames)
	}

	return response, nil
}

func (r *CustomDNSResolver) processIP(ip net.IP, question dns.Question, ttl uint32) (result []dns.RR, err error) {
	result = make([]dns.RR, 0)

	if isSupportedType(ip, question) {
		rr, err := r.createAnswerFromQuestion(question, ip, ttl)
		if err != nil {
			return nil, err
		}

		result = append(result, rr)
	}

	return result, nil
}

func (r *CustomDNSResolver) processTXT(value []string, question dns.Question, ttl uint32) (result []dns.RR, err error) {
	if question.Qtype == dns.TypeTXT {
		txt := new(dns.TXT)
		txt.Hdr = dns.RR_Header{Class: dns.ClassINET, Ttl: ttl, Rrtype: dns.TypeTXT, Name: question.Name}
		txt.Txt = value
		result = append(result, txt)
	}

	return result, nil
}

func (r *CustomDNSResolver) processSRV(
	targetSRV dns.SRV,
	question dns.Question,
	ttl uint32,
) (result []dns.RR, err error) {
	if question.Qtype == dns.TypeSRV {
		srv := new(dns.SRV)
		srv.Hdr = dns.RR_Header{Class: dns.ClassINET, Ttl: ttl, Rrtype: dns.TypeSRV, Name: question.Name}
		srv.Priority = targetSRV.Priority
		srv.Weight = targetSRV.Weight
		srv.Port = targetSRV.Port
		srv.Target = targetSRV.Target
		result = append(result, srv)
	}

	return result, nil
}

// processServiceBinding answers HTTPS or SVCB queries from a zone entry of that type.
func processServiceBinding(entry dns.RR, rrType uint16, question dns.Question) []dns.RR {
	if question.Qtype != rrType {
		return nil
	}

	rr := dns.Copy(entry)

	hdr := rr.Header()
	hdr.Name = question.Name
	hdr.Rrtype = rrType
	hdr.Class = dns.ClassINET

	return []dns.RR{rr}
}

func (r *CustomDNSResolver) processCNAME(
	ctx context.Context,
	logger *slog.Logger,
	request *model.Request,
	view *customDNSView,
	targetCname dns.CNAME,
	resolvedCnames []string,
	question dns.Question,
	ttl uint32,
) (*model.Response, error) {
	cname := new(dns.CNAME)
	cname.Hdr = dns.RR_Header{Class: dns.ClassINET, Ttl: ttl, Rrtype: dns.TypeCNAME, Name: question.Name}
	cname.Target = dns.Fqdn(targetCname.Target)
	response := model.NewResponseWithAnswers(request, []dns.RR{cname}, model.ResponseTypeCUSTOMDNS, "CUSTOM DNS")

	if question.Qtype == dns.TypeCNAME {
		return response, nil
	}

	targetWithoutDot := strings.TrimSuffix(targetCname.Target, ".")

	if slices.Contains(resolvedCnames, targetWithoutDot) {
		return nil, fmt.Errorf("CNAME loop detected: %v", append(resolvedCnames, targetWithoutDot))
	}

	cnames := resolvedCnames
	cnames = append(cnames, targetWithoutDot)

	// Target resolution must preserve the client's view and DNS options without mutating the alias.
	targetRequest := *request
	targetRequest.Req = request.Req.Copy()
	targetRequest.HasLocalRecords = false
	targetRequest.Req.Question = []dns.Question{
		{Name: dns.Fqdn(targetWithoutDot), Qtype: question.Qtype, Qclass: question.Qclass},
	}
	r.markLocalName(&targetRequest, view)

	// Resolve recursively in the view chosen for the original query.
	handled, targetResp, err := r.processRequest(ctx, logger, &targetRequest, view, cnames)
	if err != nil {
		return nil, err
	}

	if !handled {
		// the target is outside the mapping: resolve it via the rest of the chain
		logger.LogAttrs(ctx, log.LevelTrace, "go to next resolver", slog.Any("next_resolver", Name(r.next)))

		if targetResp, err = r.next.Resolve(ctx, &targetRequest); err != nil {
			return nil, err
		}
	}

	// If target resolution returns NoResponse, just return the CNAME record itself
	if targetResp == NoResponse {
		return response, nil
	}

	return aliasResponse(request.Req, cname, targetResp), nil
}

// A failed alias has the target's source and reason, without a successful CNAME answer.
func aliasResponse(query *dns.Msg, cname *dns.CNAME, target *model.Response) *model.Response {
	if isFailure(target) {
		failure := *target
		failure.Res = failureFor(query, target.Res)

		return &failure
	}

	reply := target.Res.Copy()
	reply.Id = query.Id
	reply.Question = slices.Clone(query.Question)
	reply.AuthenticatedData = false
	reply.Answer = append([]dns.RR{cname}, reply.Answer...)
	if target.RType == model.ResponseTypeBLOCKED {
		blocked := *target
		blocked.Res = reply

		return &blocked
	}

	return &model.Response{Res: reply, RType: model.ResponseTypeCUSTOMDNS, Reason: "CUSTOM DNS"}
}

func (r *CustomDNSResolver) CreateAnswerFromQuestion(newFunc createAnswerFunc) {
	r.createAnswerFromQuestion = newFunc
}
