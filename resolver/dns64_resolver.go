package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"slices"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
)

const (
	// WellKnownDNS64Prefix Well-known DNS64 prefix (RFC 6052)
	WellKnownDNS64Prefix = "64:ff9b::/96"

	// DNS constants
	edns0BufferSize  = 4096 // RFC 6891 standard EDNS0 buffer size
	ipv6Length       = 16
	dns64FallbackTTL = 600

	// RFC 6052 prefix lengths (bits)
	prefixLen96 = 96
	prefixLen64 = 64
	prefixLen56 = 56
	prefixLen48 = 48
	prefixLen40 = 40
	prefixLen32 = 32
)

// DNS64Resolver synthesizes AAAA records from A records for IPv6-only clients
type DNS64Resolver struct {
	configurable[*config.DNS64]
	typed
	NextResolver

	prefixes     []netip.Prefix
	exclusionSet []netip.Prefix
}

// NewDNS64Resolver creates a new DNS64 resolver instance
func NewDNS64Resolver(cfg config.DNS64) ChainedResolver {
	// Handle empty or unspecified prefix list - use default well-known prefix
	prefixes := cfg.Prefixes
	if len(prefixes) == 0 {
		wellKnownPrefix := netip.MustParsePrefix(WellKnownDNS64Prefix)
		prefixes = []netip.Prefix{wellKnownPrefix}
	}

	// Build exclusion set per RFC 6147 Section 5.1.4
	var exclusionSet []netip.Prefix

	if len(cfg.ExclusionSet) > 0 {
		// Use custom exclusion set if provided
		// Note: Configured prefixes are NOT automatically added when using custom exclusion set
		// Users must explicitly include them if desired
		exclusionSet = make([]netip.Prefix, len(cfg.ExclusionSet))
		copy(exclusionSet, cfg.ExclusionSet)
	} else {
		// Use default exclusion set
		// Required: IPv4-mapped addresses
		// Required: Configured DNS64 prefixes (prevents double-synthesis loops)
		// Recommended: Loopback, link-local
		defaultExclusions := []netip.Prefix{
			netip.MustParsePrefix("::ffff:0:0/96"), // IPv4-mapped addresses (required)
			netip.MustParsePrefix("::1/128"),       // Loopback (recommended)
			netip.MustParsePrefix("fe80::/10"),     // Link-local (recommended)
			// Note: ::/128 (unspecified) checked separately as special case
		}
		// Add configured DNS64 prefixes to exclusion set (RFC requirement)
		exclusionSet = slices.Concat(defaultExclusions, prefixes)
	}

	return &DNS64Resolver{
		configurable: withConfig(&cfg),
		typed:        withType("dns64"),
		prefixes:     prefixes,
		exclusionSet: exclusionSet,
	}
}

// Resolve implements the DNS64 resolver logic
func (r *DNS64Resolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	// Check if DNS64 is enabled
	if !r.IsEnabled() {
		return r.next.Resolve(ctx, request)
	}

	ctx, logger := r.log(ctx)

	// Only process AAAA queries for IN class
	if len(request.Req.Question) == 0 || request.Req.Question[0].Qtype != dns.TypeAAAA ||
		request.Req.Question[0].Qclass != dns.ClassINET {
		return r.next.Resolve(ctx, request)
	}

	qname := request.Req.Question[0].Name

	// RFC 6147 §5.5: a client requesting DO and CD keeps the original AAAA reply for its own
	// validation, before this resolver would alter the query or synthesize.
	if request.Req.CheckingDisabled {
		if opt := request.Req.IsEdns0(); opt != nil && opt.Do() {
			return r.next.Resolve(ctx, request)
		}
	}

	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("received AAAA query for %s, checking for synthesis", qname))
	}

	// Pass query to next resolver
	response, err := r.next.Resolve(ctx, request)
	if err != nil || response.Res.Truncated || response.Res.Rcode == dns.RcodeNameError ||
		response.Res.Rcode == dns.RcodeServerFailure ||
		response.RType == model.ResponseTypeBLOCKED || response.RType == model.ResponseTypeBOGUS {
		return response, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Other AAAA errors count as empty answers; SERVFAIL may be an upstream validation failure.
	// Go errors remain terminal because the DNSSEC resolver has not validated those replies.
	if response.Res.Rcode == dns.RcodeSuccess {
		filtered, hasAAAA := r.filterAAAARecords(response)
		response = filtered
		if hasAAAA {
			logger.DebugContext(ctx, "existing valid AAAA found, skipping synthesis")

			return response, nil
		}
	}

	// No valid AAAA records, query for A records and synthesize
	logger.DebugContext(ctx, "no valid AAAA found, querying for A records")

	return r.synthesizeFromA(ctx, request, response, logger)
}

func (r *DNS64Resolver) filterAAAARecords(response *model.Response) (*model.Response, bool) {
	hasUsable, hasExcluded := false, false
	for _, rr := range response.Res.Answer {
		if aaaa, ok := rr.(*dns.AAAA); ok {
			excluded := r.isInExclusionSet(aaaa.AAAA)
			hasUsable = hasUsable || !excluded
			hasExcluded = hasExcluded || excluded
		}
	}
	if !hasExcluded {
		return response, hasUsable
	}

	// Cached upstream replies may be shared, so only edit a private copy.
	filtered := *response
	filtered.Res = response.Res.Copy()
	filtered.Res.Answer = slices.DeleteFunc(filtered.Res.Answer, func(rr dns.RR) bool {
		aaaa, ok := rr.(*dns.AAAA)

		return ok && r.isInExclusionSet(aaaa.AAAA)
	})
	filtered.Res.Answer = removeSignaturesCovering(filtered.Res.Answer, map[uint16]struct{}{dns.TypeAAAA: {}})
	filtered.Res.AuthenticatedData = false

	return &filtered, hasUsable
}

// isInExclusionSet checks if an IPv6 address is in the exclusion set
func (r *DNS64Resolver) isInExclusionSet(ipv6 net.IP) bool {
	// Convert net.IP to netip.Addr efficiently without string conversion
	if len(ipv6) == ipv6Length {
		addr := netip.AddrFrom16([16]byte(ipv6))

		// Special case: unspecified address ::/128
		if addr.IsUnspecified() {
			return true
		}

		// Check against all exclusion prefixes
		for _, prefix := range r.exclusionSet {
			if prefix.Contains(addr) {
				return true
			}
		}
	}

	return false
}

// synthesizeFromA queries for A records and synthesizes AAAA records
//
//nolint:funlen // Sequential DNS64 synthesis logic naturally exceeds length limit
func (r *DNS64Resolver) synthesizeFromA(
	ctx context.Context,
	originalRequest *model.Request,
	aaaaResponse *model.Response,
	logger *slog.Logger,
) (*model.Response, error) {
	// Preserve the client subnet and other query options for the same upstream view.
	aReq := originalRequest.Req.Copy()
	aReq.Question[0].Qtype = dns.TypeA

	// Resolve the A input in the same client view and retain the cache retry state.
	aRequest := *originalRequest
	aRequest.Req = aReq

	// Send A query through next resolver
	aResponse, err := r.next.Resolve(ctx, &aRequest)
	// A typed failure may belong to a bootstrap lookup rather than this A query.
	if reply := replyTo(aReq, err); reply != nil {
		aResponse = &model.Response{Res: reply.Msg, RType: model.ResponseTypeRESOLVED, Reason: reply.Error()}
		err = nil
	}
	if err != nil {
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("A query failed: %v", err))
		}

		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if aResponse.Res.Truncated {
		// An incomplete A input cannot prove NODATA or supply a complete synthesized RRset.
		truncated := *aaaaResponse
		truncated.Res = aaaaResponse.Res.Copy()
		truncated.Res.Truncated = true

		return &truncated, nil
	}

	// RFC 6147 §5.1.6 uses A-side errors as the final answer, preserving their metadata.
	// Only the message ID and question belong to the original AAAA transaction.
	if aResponse.Res.Rcode != dns.RcodeSuccess {
		failure := *aResponse
		failure.Res = aResponse.Res.Copy()
		failure.Res.Id = originalRequest.Req.Id
		failure.Res.Question = slices.Clone(originalRequest.Req.Question)
		if failure.Res.Rcode == dns.RcodeNameError && failure.Reason == "" {
			failure.Reason = "NXDOMAIN"
		}
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf(
				"A query returned RCODE %d, returning the denial instead of synthesizing",
				aResponse.Res.Rcode,
			))
		}

		return &failure, nil
	}

	// A block is a policy decision; never translate its sink address into a reachable IPv6 address.
	if aResponse.RType == model.ResponseTypeBLOCKED {
		return model.NewResponseWithRcode(originalRequest, aResponse.Res.Rcode,
			aResponse.RType, aResponse.Reason), nil
	}

	// Extract A records from response
	aRecords := util.ExtractRecords[*dns.A](aResponse.Res)
	if len(aRecords) == 0 {
		logger.DebugContext(ctx, "no A records found, returning empty AAAA response")

		return aaaaResponse, nil
	}

	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("found %d A record(s) for synthesis", len(aRecords)))
	}

	// Extract CNAME and DNAME records for TTL calculation
	cnameRecords := util.ExtractRecords[*dns.CNAME](aResponse.Res)
	dnameRecords := util.ExtractRecords[*dns.DNAME](aResponse.Res)

	if len(cnameRecords) > 0 {
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("found %d CNAME record(s) in resolution chain", len(cnameRecords)))
		}
	}

	if len(dnameRecords) > 0 {
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("found %d DNAME record(s) in resolution chain", len(dnameRecords)))
		}
	}

	// Synthesize AAAA records
	synthesizedAAAA := r.synthesizeAAAARecords(ctx, aRecords, cnameRecords, dnameRecords,
		dns64NegativeTTL(aaaaResponse.Res), logger)

	// Build response
	syntheticResponse := new(dns.Msg)
	syntheticResponse.SetReply(originalRequest.Req)
	syntheticResponse.Authoritative = aResponse.Res.Authoritative
	syntheticResponse.RecursionAvailable = aResponse.Res.RecursionAvailable
	syntheticResponse.AuthenticatedData = false // The synthesized RRset itself is unsigned.

	// Add CNAME/DNAME records first, then synthesized AAAA records
	for _, cname := range cnameRecords {
		syntheticResponse.Answer = append(syntheticResponse.Answer, cname)
	}
	for _, dname := range dnameRecords {
		syntheticResponse.Answer = append(syntheticResponse.Answer, dname)
	}
	for _, aaaa := range synthesizedAAAA {
		syntheticResponse.Answer = append(syntheticResponse.Answer, aaaa)
	}

	// RFC 6147 §5.4 retains A-side authority; final normalization needs private records.
	for _, record := range aResponse.Res.Ns {
		syntheticResponse.Ns = append(syntheticResponse.Ns, dns.Copy(record))
	}

	// Copy additional section unchanged (RFC 6147 Section 5.3.2)
	syntheticResponse.Extra = aResponse.Res.Extra

	if logger.Enabled(ctx, slog.LevelInfo) {
		logger.InfoContext(ctx, fmt.Sprintf(
			"synthesized %d AAAA records from %d A records",
			len(synthesizedAAAA),
			len(aRecords),
		))
	}

	return &model.Response{
		Res:    syntheticResponse,
		RType:  model.ResponseTypeSYNTHESIZED,
		Reason: "DNS64",
	}, nil
}

// replyTo searches wrapped and joined errors for a reply bound to this transaction.
func replyTo(query *dns.Msg, err error) *UpstreamServerError {
	if reply, ok := errors.AsType[*UpstreamServerError](err); ok && reply != nil && reply.Msg != nil &&
		reply.Msg.Id == query.Id && responseMatchesRequest(query, reply.Msg) {
		return reply
	}
	if wrapped, ok := err.(interface{ Unwrap() []error }); ok {
		for _, member := range wrapped.Unwrap() {
			if reply := replyTo(query, member); reply != nil {
				return reply
			}
		}
	} else if wrapped := errors.Unwrap(err); wrapped != nil {
		return replyTo(query, wrapped)
	}

	return nil
}

// calculateMinimumTTL calculates the minimum TTL across all records in the resolution chain
func calculateMinimumTTL(
	ctx context.Context,
	aRecords []*dns.A,
	cnameRecords []*dns.CNAME,
	dnameRecords []*dns.DNAME,
	logger *slog.Logger,
) uint32 {
	minTTL := uint32(math.MaxUint32)
	var source string

	// Include A record TTLs
	for _, aRecord := range aRecords {
		if aRecord.Hdr.Ttl < minTTL {
			minTTL = aRecord.Hdr.Ttl
			source = "A"
		}
	}

	// Include CNAME record TTLs (if CNAME chain exists)
	for _, cnameRecord := range cnameRecords {
		if cnameRecord.Hdr.Ttl < minTTL {
			minTTL = cnameRecord.Hdr.Ttl
			source = "CNAME"
		}
	}

	// Include DNAME record TTLs (if DNAME redirect exists)
	for _, dnameRecord := range dnameRecords {
		if dnameRecord.Hdr.Ttl < minTTL {
			minTTL = dnameRecord.Hdr.Ttl
			source = "DNAME"
		}
	}

	if source != "" && logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf(
			"using minimum TTL %d from resolution chain (sources: %v)",
			minTTL,
			[]string{source},
		))
	}

	return minTTL
}

// synthesizeAAAARecords creates AAAA records from A records using configured prefixes
func (r *DNS64Resolver) synthesizeAAAARecords(
	ctx context.Context,
	aRecords []*dns.A,
	cnameRecords []*dns.CNAME,
	dnameRecords []*dns.DNAME,
	negativeTTL uint32,
	logger *slog.Logger,
) []*dns.AAAA {
	// Calculate minimum TTL across ALL records in the resolution chain for cache coherency
	minTTL := min(negativeTTL, calculateMinimumTTL(ctx, aRecords, cnameRecords, dnameRecords, logger))

	// Synthesize AAAA records
	var aaaaRecords []*dns.AAAA

	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("synthesizing with %d prefix(es): %v", len(r.prefixes), r.prefixes))
	}

	for _, aRecord := range aRecords {
		for _, prefix := range r.prefixes {
			ipv6 := embedIPv4InIPv6(aRecord.A, prefix)
			if ipv6 == nil {
				logger.WarnContext(ctx, fmt.Sprintf("failed to embed IPv4 %s in prefix %s", aRecord.A, prefix))

				continue
			}

			aaaa := &dns.AAAA{
				Hdr: dns.RR_Header{
					Name:   aRecord.Hdr.Name,
					Rrtype: dns.TypeAAAA,
					Class:  dns.ClassINET,
					Ttl:    minTTL,
				},
				AAAA: ipv6,
			}
			aaaaRecords = append(aaaaRecords, aaaa)

			if logger.Enabled(ctx, slog.LevelDebug) {
				logger.DebugContext(ctx, fmt.Sprintf(
					"synthesized %s AAAA %s (from A %s, prefix %s, TTL %d)",
					aaaa.Hdr.Name,
					ipv6,
					aRecord.A,
					prefix,
					minTTL,
				))
			}
		}
	}

	return aaaaRecords
}

func dns64NegativeTTL(response *dns.Msg) uint32 {
	minTTL := uint32(math.MaxUint32)
	found := false
	for _, rr := range response.Ns {
		if soa, ok := rr.(*dns.SOA); ok && soa.Hdr.Class == dns.ClassINET {
			minTTL = min(minTTL, soa.Hdr.Ttl)
			found = true
		}
	}
	if !found {
		// RFC 6147 bounds synthesis without a negative SOA to ten minutes.
		return dns64FallbackTTL
	}

	return minTTL
}

// embedIPv4InIPv6 embeds an IPv4 address into an IPv6 prefix per RFC 6052
func embedIPv4InIPv6(ipv4 net.IP, prefix netip.Prefix) net.IP {
	// Get IPv4 bytes
	ipv4Bytes := ipv4.To4()
	if ipv4Bytes == nil {
		return nil
	}

	// Start with the prefix address as IPv6 base
	prefixAddr := prefix.Addr().As16()
	ipv6 := make(net.IP, ipv6Length)
	copy(ipv6, prefixAddr[:])

	// Embed IPv4 address based on prefix length
	// RFC 6052 Section 2.2 defines the bit positions
	switch prefix.Bits() {
	case prefixLen96:
		// IPv4 at bits 96-127 (bytes 12-15)
		// Format: Prefix(96) | IPv4(32)
		copy(ipv6[12:16], ipv4Bytes)

	case prefixLen64:
		// IPv4 at bits 72-103 (bytes 9-12)
		// Format: Prefix(64) | u(8) | IPv4(32) | Suffix(24)
		// Note: Byte 8 (u) is reserved and MUST be 0
		copy(ipv6[9:13], ipv4Bytes)
		ipv6[8] = 0 // Ensure reserved byte is zero

	case prefixLen56:
		// IPv4 split: bits 56-63 (byte 7) and 72-95 (bytes 9-11)
		// Format: Prefix(56) | IPv4[0](8) | u(8) | IPv4[1-3](24) | Suffix(40)
		ipv6[7] = ipv4Bytes[0]
		copy(ipv6[9:12], ipv4Bytes[1:4])
		ipv6[8] = 0 // Ensure reserved byte is zero

	case prefixLen48:
		// IPv4 split: bits 48-63 (bytes 6-7) and 72-87 (bytes 9-10)
		// Format: Prefix(48) | IPv4[0-1](16) | u(8) | IPv4[2-3](16) | Suffix(56)
		copy(ipv6[6:8], ipv4Bytes[0:2])
		copy(ipv6[9:11], ipv4Bytes[2:4])
		ipv6[8] = 0 // Ensure reserved byte is zero

	case prefixLen40:
		// IPv4 split: bits 40-63 (bytes 5-7) and 72-79 (byte 9)
		// Format: Prefix(40) | IPv4[0-2](24) | u(8) | IPv4[3](8) | Suffix(48)
		copy(ipv6[5:8], ipv4Bytes[0:3])
		ipv6[9] = ipv4Bytes[3]
		ipv6[8] = 0 // Ensure reserved byte is zero

	case prefixLen32:
		// IPv4 at bits 32-63 (bytes 4-7)
		// Format: Prefix(32) | IPv4(32) | u(8) | Suffix(56)
		copy(ipv6[4:8], ipv4Bytes)
		ipv6[8] = 0 // Ensure reserved byte is zero

	default:
		// Should never happen if validation is correct
		return nil
	}

	return ipv6
}
