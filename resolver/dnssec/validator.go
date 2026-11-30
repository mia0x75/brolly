// Package dnssec implements DNSSEC validation per RFC 4033, 4034, 4035, and 5155.
//
// This package provides cryptographic validation of DNS responses using DNSSEC
// signatures. It validates chains of trust from configured trust anchors down
// to target domains, verifies RRSIGs, and handles authenticated denial of
// existence (NSEC/NSEC3).
//
// Example usage:
//
//	// Create trust anchor store
//	trustAnchors, err := dnssec.NewTrustAnchorStore(nil) // Uses default root anchors
//	if err != nil {
//		log.Fatal(err)
//	}
//
//	// Initialize:
//	validator := dnssec.NewValidator(
//		ctx,
//		trustAnchors,
//		logger,
//		upstream,
//		1,   // cacheExpirationHours
//		10,  // maxChainDepth
//		150, // maxNSEC3Iterations
//		30,  // maxUpstreamQueries
//		3600, // clockSkewToleranceSec
//	)
//
//	// Validate a response
//	result := validator.ValidateResponse(ctx, response, question)
//	switch result {
//	case dnssec.ValidationResultSecure:
//		// Response is cryptographically validated
//	case dnssec.ValidationResultInsecure:
//		// Unsigned zone (no DNSSEC)
//	case dnssec.ValidationResultBogus:
//		// Invalid DNSSEC (should reject)
//	case dnssec.ValidationResultIndeterminate:
//		// Could not complete validation
//	}
package dnssec

//go:generate go tool go-enum -f=$GOFILE --marshal --names --values

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mia0x75/brolly/cache"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
)

const (
	ednsUDPSize = 4096 // EDNS UDP buffer size for DNSSEC queries

	// validationCacheSize caps the DNSSEC validation result cache.
	validationCacheSize = 10000
)

var (
	errUnsupportedRSAExponent = errors.New("unsupported RSA exponent exceeds Go crypto limit")
	errInsecureChain          = errors.New("chain of trust is insecure (no DS records in parent)")
	// errIndeterminateChain marks an RRSIG that was skipped because its signer's chain of
	// trust could not be completed (a DS/DNSKEY sub-query timed out or the upstream was
	// unreachable), as opposed to a genuine cryptographic failure. It must propagate as
	// Indeterminate ("could not validate"), never Bogus - see determineFinalValidationResult.
	errIndeterminateChain = errors.New("chain of trust is indeterminate (incomplete/unreachable)")
	// errDNSKEYUnavailable marks a transient failure to fetch a zone's DNSKEY RRset (upstream
	// error/timeout or SERVFAIL). Like errIndeterminateChain this is "could not validate",
	// not proof of an invalid signature, so it must not be funnelled to Bogus. Distinct from a
	// DNSKEY response that arrives but contains no key, which stays a genuine failure.
	errDNSKEYUnavailable = errors.New("DNSKEY could not be retrieved (unreachable)")
	// errBogusChain marks an RRSIG skipped because its signer's chain of trust is provably
	// invalid (e.g. a DS digest mismatch) - genuine evidence of tampering, NOT mere
	// unreachability. It is a genuine failure and must dominate any Indeterminate sibling, so
	// Bogus always wins within an RRset (mirroring the cross-RRset precedence in validateRRsets).
	errBogusChain = errors.New("chain of trust is bogus")
)

// Resolver is the interface for DNS resolution (minimal interface to avoid import cycles)
type Resolver interface {
	Resolve(ctx context.Context, request *model.Request) (*model.Response, error)
}

// ValidationResult represents the result of DNSSEC validation ENUM(
// Secure // Valid DNSSEC signatures and chain of trust
// Insecure // No DNSSEC (unsigned zone)
// Bogus // Invalid DNSSEC (failed validation)
// Indeterminate // Validation could not be completed
// )
type ValidationResult int

// Validator validates DNSSEC signatures and chains of trust
type Validator struct {
	trustAnchors          *TrustAnchorStore
	logger                *slog.Logger
	upstream              Resolver // Used to query for DNSKEY and DS records
	validationCache       cache.ExpiringCache[zoneStatus]
	cacheExpiration       time.Duration
	maxChainDepth         uint // Maximum depth for chain of trust validation
	maxNSEC3Iterations    uint // Maximum NSEC3 iterations (RFC 5155 §10.3)
	maxUpstreamQueries    uint // Maximum upstream queries per validation (DoS protection)
	clockSkewToleranceSec uint // Clock skew tolerance in seconds (RFC 6781 §4.1.2)
}

// NewValidator creates a new DNSSEC validator with the given configuration.
//
// Parameters:
//   - ctx: Context for the validator lifecycle (used for cache cleanup)
//   - trustAnchors: Trust anchor store containing root and/or zone-specific DNSSEC trust anchors
//   - logger: Logger for validation events and debugging
//   - upstream: Resolver to use for querying DNSKEY and DS records
//   - cacheExpirationHours: How long to cache validation results (0 defaults to 1 hour)
//   - maxChainDepth: Maximum domain label depth to validate (0 defaults to 10, prevents DoS)
//   - maxNSEC3Iterations: Maximum NSEC3 iterations (0 defaults to 150, prevents DoS)
//   - maxUpstreamQueries: Maximum upstream queries per validation (0 defaults to 30, prevents DoS)
//   - clockSkewToleranceSec: Clock skew tolerance in seconds (0 defaults to 3600 = 1 hour)
//
// Returns a configured Validator ready for use.
func NewValidator(
	ctx context.Context,
	trustAnchors *TrustAnchorStore,
	logger *slog.Logger,
	upstream Resolver,
	cacheExpirationHours uint,
	maxChainDepth uint,
	maxNSEC3Iterations uint,
	maxUpstreamQueries uint,
	clockSkewToleranceSec uint,
) *Validator {
	// Set defaults if not configured
	if cacheExpirationHours == 0 {
		cacheExpirationHours = 1
	}
	if maxChainDepth == 0 {
		maxChainDepth = 10
	}
	if maxNSEC3Iterations == 0 {
		maxNSEC3Iterations = 150 // RFC 5155 §10.3 recommended limit
	}
	if maxUpstreamQueries == 0 {
		maxUpstreamQueries = 30 // Reasonable default for chain validation
	}
	if clockSkewToleranceSec == 0 {
		clockSkewToleranceSec = 3600 // 1 hour default (matches Unbound/BIND)
	}

	return &Validator{
		trustAnchors: trustAnchors,
		logger:       logger,
		upstream:     upstream,
		validationCache: cache.NewCache[zoneStatus](cache.Options{
			CleanupInterval: time.Hour,
			MaxSize:         validationCacheSize,
		}),
		cacheExpiration:       time.Duration(cacheExpirationHours) * time.Hour,
		maxChainDepth:         maxChainDepth,
		maxNSEC3Iterations:    maxNSEC3Iterations,
		maxUpstreamQueries:    maxUpstreamQueries,
		clockSkewToleranceSec: clockSkewToleranceSec,
	}
}

// ValidateResponse validates a DNS response's DNSSEC signatures according to RFC 4035.
//
// This function performs the following validation steps:
//  1. Checks if the response contains DNSSEC signatures (RRSIG records)
//  2. If unsigned, returns ValidationResultInsecure
//  3. If signed, validates all RRsets in the answer section:
//     - Verifies RRSIG signatures match the RRset data
//     - Validates signature time windows (inception/expiration)
//     - Walks the chain of trust from root to the domain
//     - Verifies DNSKEYs against DS records or trust anchors
//  4. Returns ValidationResultSecure if all checks pass
//  5. Returns ValidationResultBogus if validation fails
//
// Parameters:
//   - ctx: Context for the validation operation
//   - response: DNS response message to validate
//   - question: Original DNS question for context
//
// Returns one of: ValidationResultSecure, ValidationResultInsecure,
// ValidationResultBogus, or ValidationResultIndeterminate
func (v *Validator) ValidateResponse(
	ctx context.Context,
	response *dns.Msg,
	question dns.Question,
) ValidationResult {
	if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, "DNSSEC validation requested for "+question.Name)
	}

	// Initialize query budget for this validation request (DoS protection); every sub-query of
	// the validation draws from it
	ctx = withQueryBudget(ctx, int(v.maxUpstreamQueries))

	var result ValidationResult

	// Dispatch to appropriate validator based on response type
	switch {
	case !v.hasAnySignatures(response):
		// A response with no RRSIGs does NOT automatically mean the zone is unsigned.
		// Determine the zone's security status first: if the zone is signed (chains to
		// a trust anchor) then a missing-signature answer is forged, not insecure.
		result = v.classifyUnsignedResponse(ctx, question)
	case len(response.Answer) > 0:
		result = v.validateAnswer(ctx, response, question)
	case v.isNegativeResponse(response):
		result = v.validateNegativeResponse(ctx, response, question)
	case v.hasAuthorityOrAdditional(response):
		result = v.validateAuthorityOrAdditional(ctx, response, question)
	default:
		result = ValidationResultInsecure
	}

	// A validation that ran out of query budget is incomplete. Unlike an unreachable upstream, the
	// response itself can force this, so its answer is refused instead of passed on unvalidated.
	if result == ValidationResultIndeterminate && queryBudgetExhausted(ctx) {
		v.logger.WarnContext(ctx, "Query budget exhausted while validating "+question.Name+" - treating as Bogus")

		result = ValidationResultBogus
	}

	return result
}

// hasAnySignatures checks if response contains any RRSIG records
func (v *Validator) hasAnySignatures(response *dns.Msg) bool {
	return len(extractRRSIGs(response.Answer)) > 0 ||
		len(extractRRSIGs(response.Ns)) > 0 ||
		len(extractRRSIGs(response.Extra)) > 0
}

// classifyUnsignedResponse determines the validation result for a response that
// carries no RRSIG records. Per RFC 4035 §5.2 the absence of signatures only means
// "insecure" if the queried name is provably below an insecure delegation. If the
// enclosing zone is secure (chains to a trust anchor) with no authenticated proof of
// an insecure delegation, an unsigned answer is bogus, not insecure.
func (v *Validator) classifyUnsignedResponse(ctx context.Context, question dns.Question) ValidationResult {
	status := v.checkZoneSecurityStatus(ctx, question.Name)
	if status == ValidationResultSecure {
		v.logger.WarnContext(ctx, "No RRSIG for "+question.Name+" but zone is secure - treating unsigned answer as bogus")

		return ValidationResultBogus
	}

	// Insecure (genuinely unsigned zone) or Indeterminate (cannot determine).
	if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("No RRSIG for %s - zone status %s", question.Name, status.String()))
	}

	return status
}

// validateAnswer validates the answer section of a response
func (v *Validator) validateAnswer(
	ctx context.Context, response *dns.Msg, question dns.Question,
) ValidationResult {
	result := v.validateRRsets(ctx, response.Answer, question.Name, response.Ns, question.Name)
	if result == ValidationResultBogus {
		return result
	}
	terminal, complete, valid := answerTerminal(response.Answer, question)
	if !valid || (complete && response.Rcode == dns.RcodeNameError) {
		return ValidationResultBogus
	}
	if response.Rcode == dns.RcodeNameError ||
		(response.Rcode == dns.RcodeSuccess && !complete && hasDenialRecords(response.Ns)) {
		question.Name = terminal
		result = mergeValidationResults(result, v.validateNegativeResponse(ctx, response, question))
	}
	if result != ValidationResultSecure {
		v.logger.WarnContext(ctx, fmt.Sprintf("Answer validation failed for %s: %s", question.Name, result.String()))
	} else {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "DNSSEC validation succeeded for "+question.Name)
		}
	}

	return result
}

// isNegativeResponse checks if response is NXDOMAIN or NODATA
// Per RFC 4035 §5.4: NXDOMAIN (Rcode=3) or NODATA (Rcode=0 with no answer RRs)
func (v *Validator) isNegativeResponse(response *dns.Msg) bool {
	if response.Rcode == dns.RcodeNameError {
		return true // NXDOMAIN
	}
	// NODATA: Success with no answer section
	if response.Rcode == dns.RcodeSuccess && len(response.Answer) == 0 {
		return true
	}

	return false
}

// validateNegativeResponse validates NXDOMAIN or NODATA responses
func (v *Validator) validateNegativeResponse(
	ctx context.Context, response *dns.Msg, question dns.Question,
) ValidationResult {
	nsSigs := extractRRSIGs(response.Ns)
	if len(nsSigs) == 0 {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "No signatures in authority section for denial of existence: "+question.Name)
		}

		return v.classifyUnsignedResponse(ctx, question)
	}

	result := v.validateDenialOfExistence(ctx, response, question)
	if result != ValidationResultSecure {
		v.logger.WarnContext(ctx, fmt.Sprintf(
			"Denial of existence validation failed for %s: %s",
			question.Name,
			result.String(),
		))
	} else {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "Denial of existence validated for "+question.Name)
		}
	}

	return result
}

// hasAuthorityOrAdditional checks if response has signatures in NS or Extra sections
func (v *Validator) hasAuthorityOrAdditional(response *dns.Msg) bool {
	return len(extractRRSIGs(response.Ns)) > 0 || len(extractRRSIGs(response.Extra)) > 0
}

// validateAuthorityOrAdditional validates authority or additional sections
func (v *Validator) validateAuthorityOrAdditional(
	ctx context.Context, response *dns.Msg, question dns.Question,
) ValidationResult {
	// Combine authority and additional sections for validation
	sectionsToValidate := make([]dns.RR, 0, len(response.Ns)+len(response.Extra))
	sectionsToValidate = append(sectionsToValidate, response.Ns...)
	sectionsToValidate = append(sectionsToValidate, response.Extra...)

	if len(sectionsToValidate) == 0 {
		return ValidationResultInsecure
	}

	result := v.validateRRsets(ctx, sectionsToValidate, question.Name, response.Ns, question.Name)
	if result != ValidationResultSecure {
		v.logger.WarnContext(ctx, fmt.Sprintf(
			"Authority/Additional validation failed for %s: %s",
			question.Name,
			result.String(),
		))
	}

	return result
}

// extractRRSIGs extracts all RRSIG records from a slice of RRs
func extractRRSIGs(rrs []dns.RR) []*dns.RRSIG {
	return util.ExtractRecordsFromSlice[*dns.RRSIG](rrs)
}

// rrsetKey uniquely identifies an RRset by owner name and type
// Per RFC 4035: An RRset is a set of RRs with the same owner name, class, and type
type rrsetKey struct {
	name   string // Owner name (FQDN)
	rrType uint16 // Record type
}

// groupRRsetsByNameAndType groups RRs by their owner name and type (excluding RRSIGs)
// This is critical for DNSSEC validation: each RRset must contain only records
// with the same owner name. For CNAME chains, each CNAME is a separate RRset.
func groupRRsetsByNameAndType(rrs []dns.RR) map[rrsetKey][]dns.RR {
	rrsets := make(map[rrsetKey][]dns.RR)
	for _, rr := range rrs {
		if _, isSig := rr.(*dns.RRSIG); !isSig {
			key := rrsetKey{
				name:   dns.Fqdn(rr.Header().Name),
				rrType: rr.Header().Rrtype,
			}
			rrsets[key] = append(rrsets[key], rr)
		}
	}

	return rrsets
}

// validateRRsets validates all RRsets in a section
func (v *Validator) validateRRsets(
	ctx context.Context, rrs []dns.RR, domain string, nsRecords []dns.RR, qname string,
) ValidationResult {
	// Extract all RRSIGs
	sigs := extractRRSIGs(rrs)
	if len(sigs) == 0 {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "No RRSIGs found in section for "+domain)
		}

		return ValidationResultInsecure
	}

	// Group RRs by owner name and type
	// Per RFC 4035: Each RRset must have the same owner name, class, and type
	rrsets := groupRRsetsByNameAndType(rrs)

	result := ValidationResultSecure
	for key, rrset := range rrsets {
		result = mergeValidationResults(result,
			v.validateSingleRRset(ctx, key.rrType, rrset, sigs, key.name, nsRecords, qname))
		if result == ValidationResultBogus {
			return result
		}
	}

	return result
}

// validateSingleRRset validates a single RRset with its signatures
func (v *Validator) validateSingleRRset(
	ctx context.Context, rrType uint16, rrset []dns.RR, sigs []*dns.RRSIG,
	domain string, nsRecords []dns.RR, qname string,
) ValidationResult {
	// Find matching RRSIGs for this RRset
	// Per RFC 6840 §5.11, we should prefer stronger algorithms to prevent downgrade attacks
	// RRSIGs must match both the type covered AND the owner name
	matchingRRSIGs := findMatchingRRSIGs(sigs, dns.Fqdn(domain), rrType)

	if len(matchingRRSIGs) == 0 {
		// RFC 4035 §5.2: Before treating missing RRSIG as Bogus, check if the zone is insecure (unsigned)
		// This handles cases where CNAME chains cross zone boundaries with different security statuses
		rrsetName := dns.Fqdn(rrset[0].Header().Name)

		return v.handleMissingRRSIG(ctx, rrType, rrsetName)
	}

	// RFC 4035 §5.3.1: Try all RRSIGs in order of preference (strongest algorithm first)
	// Per RFC 4035 §2.2: If ANY signature verifies successfully, the RRset is Secure
	// Only if ALL signatures fail should we return Bogus or Insecure
	sortedSigs := v.sortRRSIGsByStrength(matchingRRSIGs)

	var (
		lastErr                 error
		hasUnsupportedSignature bool
		hasOtherFailure         bool
		hasInsecureChain        bool
		hasIndeterminateChain   bool
	)

	for _, matchingSig := range sortedSigs {
		success, err := v.tryVerifyWithRRSIG(ctx, rrset, matchingSig, domain, nsRecords, qname, rrType)
		if success {
			// Check if signature verified but chain is insecure
			if errors.Is(err, errInsecureChain) {
				// Signature verified cryptographically, but no chain of trust to root
				// Per RFC 5155 §6: Zone is signed but delegation is insecure (NSEC3 Opt-Out)
				hasInsecureChain = true

				continue
			}

			// At least one signature verified successfully with full chain of trust
			return ValidationResultSecure
		}

		switch {
		case err == nil:
			// Skipped for a non-failure reason (e.g. signer-name mismatch) - track nothing.
		case errors.Is(err, errUnsupportedRSAExponent):
			// Track unsupported signatures but continue trying others
			hasUnsupportedSignature = true
		case errors.Is(err, errIndeterminateChain):
			// Validation data could not be gathered (transient/unreachable) - this is
			// "could not determine", not a cryptographic failure.
			hasIndeterminateChain = true
			lastErr = err
		default:
			// A genuine failure (signature did not verify, no matching key, bogus chain, ...).
			// This dominates any Indeterminate sibling so Bogus wins within the RRset.
			hasOtherFailure = true
			lastErr = err
		}
	}

	// Determine final result based on failure types
	return v.determineFinalValidationResult(
		ctx, domain, len(sortedSigs), hasInsecureChain, hasUnsupportedSignature, hasOtherFailure,
		hasIndeterminateChain, lastErr,
	)
}

// determineFinalValidationResult determines the validation result when all RRSIGs have been tried
func (v *Validator) determineFinalValidationResult(
	ctx context.Context,
	domain string, sigCount int, hasInsecureChain, hasUnsupportedSignature, hasOtherFailure,
	hasIndeterminateChain bool, lastErr error,
) ValidationResult {
	// Check if any signature verified with insecure chain
	// This takes precedence over other failure types
	if hasInsecureChain {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "RRSIG verified for "+domain+
				" but chain of trust is insecure (no DS in parent) - treating as Insecure")
		}

		return ValidationResultInsecure
	}

	// All RRSIGs failed - determine result based on failure types
	// Per RFC 4035 §2.2: Treat unsupported algorithms as Insecure only if NO other errors occurred
	if hasUnsupportedSignature && !hasOtherFailure && !hasIndeterminateChain {
		v.logger.WarnContext(ctx, "All RRSIG signatures for "+domain+
			" use unsupported algorithms - treating as Insecure per RFC 4035 §2.2")

		return ValidationResultInsecure
	}

	// No signature failed cryptographically, but at least one could not be validated because
	// its chain of trust was unreachable (transient DS/DNSKEY sub-query failure). This is
	// "validation could not be completed" - Indeterminate, NOT Bogus. Reporting it Bogus turns
	// a momentary upstream blip into SERVFAIL "bogus signatures". At the resolver
	// layer Indeterminate clears AD and serves the answer; the next query re-validates once the
	// upstream recovers. A genuine forged/invalid signature still sets hasOtherFailure -> Bogus,
	// and an unsigned answer (no RRSIG) never reaches here - it stays fail-closed (GHSA-x845-2f78-7v36).
	if hasIndeterminateChain && !hasOtherFailure {
		v.logger.WarnContext(ctx, fmt.Sprintf(
			"Could not complete chain of trust for %s (tried %d signatures), last error: %v - treating as Indeterminate",
			domain,
			sigCount,
			lastErr,
		))

		return ValidationResultIndeterminate
	}

	// At least one signature failed validation (not just unsupported) - this is Bogus
	v.logger.WarnContext(ctx, fmt.Sprintf(
		"All RRSIG verification attempts failed for %s (tried %d signatures), last error: %v",
		domain,
		sigCount,
		lastErr,
	))

	return ValidationResultBogus
}

// tryVerifyWithRRSIG attempts to verify an RRset with a single RRSIG
// Returns true if verification succeeded, false otherwise
func (v *Validator) tryVerifyWithRRSIG(
	ctx context.Context, rrset []dns.RR, matchingSig *dns.RRSIG, domain string,
	nsRecords []dns.RR, qname string, rrType uint16,
) (bool, error) {
	// Validate signer name
	signerName := matchingSig.SignerName
	rrsetName := dns.Fqdn(rrset[0].Header().Name)

	// RFC 4035 §2.2: For DNSKEY RRsets, the signer must equal the owner (self-signed at zone apex).
	// Compare names in canonical, case-insensitive form per RFC 4034 §6.
	isDNSKEY := rrType == dns.TypeDNSKEY
	if isDNSKEY && dns.CanonicalName(signerName) != dns.CanonicalName(rrsetName) {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "Skipping RRSIG: DNSKEY signer "+signerName+
				" must equal owner "+rrsetName+" (RFC 4035 §2.2)")
		}

		return false, nil
	}
	// For non-DNSKEY RRsets, signer must be a parent of the RRset owner
	if !isDNSKEY && !validateSignerName(signerName, rrsetName) {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "Skipping RRSIG: signer name "+signerName+
				" is not a parent of RRset owner "+rrsetName)
		}

		return false, nil
	}

	// Validate the signer's DNSKEY RRset via the chain of trust. Only keys from that validated
	// RRset may verify the signature: a key from any other DNSKEY response is unauthenticated.
	chainResult, signerKeys := v.walkChainOfTrust(ctx, signerName)

	// Skip verification if the chain of trust could not be established. Distinguish the two
	// reasons: an Indeterminate chain (a DS/DNSKEY sub-query timed out / upstream unreachable)
	// is a transient "could not validate" and must propagate as Indeterminate, NOT Bogus.
	// A Bogus chain (e.g. a DS digest mismatch) is a genuine failure and stays
	// Bogus via the default in determineFinalValidationResult.
	if chainResult == ValidationResultIndeterminate {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf(
				"Skipping RRSIG (algorithm=%d, keytag=%d): chain of trust is indeterminate (unreachable)",
				matchingSig.Algorithm,
				matchingSig.KeyTag,
			))
		}

		return false, errIndeterminateChain
	}

	if chainResult == ValidationResultBogus {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf(
				"Skipping RRSIG (algorithm=%d, keytag=%d): chain of trust validation failed: %s",
				matchingSig.Algorithm,
				matchingSig.KeyTag,
				chainResult.String(),
			))
		}

		// A provably-bogus chain is a genuine failure: report it as such so it dominates any
		// Indeterminate sibling RRSIG and is surfaced in the final Bogus log (not "<nil>").
		return false, errBogusChain
	}

	if chainResult == ValidationResultInsecure {
		// The signer is below an insecure delegation (e.g. NSEC3 Opt-Out): it has no
		// authenticated keys, so its signatures prove nothing (RFC 4035 §5.2). The RRset is
		// insecure too, unless a trust anchor below the signer covers it.
		if v.hasTrustAnchorBelow(signerName, rrsetName) {
			return false, errBogusChain
		}

		return true, errInsecureChain
	}

	// Verify the signature with the matching key of the signer's validated DNSKEY RRset
	return v.verifyWithSignerKeys(ctx, rrset, matchingSig, signerKeys, nsRecords, qname, domain)
}

// verifyWithSignerKeys verifies an RRset with the key of signerKeys, the signer's validated
// DNSKEY RRset, that the RRSIG names
func (v *Validator) verifyWithSignerKeys(
	ctx context.Context,
	rrset []dns.RR, matchingSig *dns.RRSIG, signerKeys []*dns.DNSKEY, nsRecords []dns.RR, qname, domain string,
) (bool, error) {
	matchingKey := findMatchingDNSKEY(signerKeys, matchingSig.KeyTag, matchingSig.Algorithm)
	if matchingKey == nil {
		return false, fmt.Errorf("no DNSKEY with key tag %d and algorithm %d in the validated DNSKEY RRset of %s",
			matchingSig.KeyTag, matchingSig.Algorithm, matchingSig.SignerName)
	}

	// Check for unsupported RSA exponents (Go crypto limitation). RSA/SHA-256 and RSA/SHA-512
	// keys with an exponent above 2^31-1 are verified by the math/big fallback in verifyRRSIG;
	// only RSA/SHA-1 (deprecated) remains unsupported and degrades the zone to Insecure.
	if hasUnsupportedRSAExponent(matchingKey) && !rsaKeyNeedsBigMath(matchingKey) {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf(
				"DNSKEY for %s (algorithm=%d, keytag=%d) has an RSA exponent that neither Go crypto "+
					"nor the math/big fallback can verify - treating zone as Insecure per RFC 4035 §2.2",
				domain,
				matchingSig.Algorithm,
				matchingSig.KeyTag,
			))
		}

		return false, errUnsupportedRSAExponent
	}

	if err := v.verifyRRSIG(ctx, rrset, matchingSig, matchingKey, nsRecords, qname); err != nil {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf(
				"RRSIG verification failed for algorithm=%d, keytag=%d: %v (trying next RRSIG if available)",
				matchingSig.Algorithm,
				matchingSig.KeyTag,
				err,
			))
		}

		return false, err
	}

	// Verification succeeded with full chain of trust!
	if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf(
			"Successfully verified RRset for %s with algorithm=%d, keytag=%d",
			domain,
			matchingSig.Algorithm,
			matchingSig.KeyTag,
		))
	}

	return true, nil
}

// handleMissingRRSIG determines the validation result when no RRSIG is found for an RRset
// Per RFC 4035 §5.2, we must check if the zone is unsigned before treating it as Bogus
func (v *Validator) handleMissingRRSIG(ctx context.Context, rrType uint16, rrsetName string) ValidationResult {
	// Check if this zone is unsigned by checking for DS records
	zoneSecurityStatus := v.checkZoneSecurityStatus(ctx, rrsetName)

	if zoneSecurityStatus == ValidationResultInsecure {
		// Zone is unsigned/insecure - unsigned RRsets are acceptable per RFC 4035 §5.2
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf(
				"RRset type %d in %s has no RRSIG, but zone is insecure - acceptable",
				rrType,
				rrsetName,
			))
		}

		return ValidationResultInsecure
	}

	if zoneSecurityStatus == ValidationResultIndeterminate {
		// Cannot determine zone security status - treat conservatively as Indeterminate
		v.logger.WarnContext(ctx, "Cannot determine security status for zone of "+rrsetName+" - treating as indeterminate")

		return ValidationResultIndeterminate
	}

	// Zone is secure (has DS records) but RRSIG missing - this is Bogus
	v.logger.WarnContext(ctx, fmt.Sprintf("No RRSIG found for RRset type %d in %s (zone is secure)", rrType, rrsetName))

	return ValidationResultBogus
}

// checkZoneSecurityStatus determines if a zone is signed (Secure) or unsigned (Insecure)
// by checking for DS records in the parent zone.
// Per RFC 4035 §5.2: A zone is insecure if there's an authenticated NSEC/NSEC3 proving no DS exists.
// A zone is secure if DS records exist.
// Returns: Secure, Insecure, or Indeterminate
//
//nolint:funlen // guarded, multiline diagnostics keep trust-anchor and DS verification checks together
func (v *Validator) checkZoneSecurityStatus(ctx context.Context, domain string) ValidationResult {
	domain = dns.Fqdn(domain)

	// Check cache first - we may have already validated this zone
	if cached, found := v.getCachedValidation(ctx, domain); found {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("Using cached security status for %s: %s", domain, cached.String()))
		}

		return cached
	}

	// A configured trust anchor is an operator-asserted secure entry point: by
	// definition the zone is signed. This covers both the IANA root anchor and any
	// custom anchor, and is what lets us reject unsigned answers for a signed zone.
	if v.trustAnchors.HasTrustAnchor(domain) {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("Domain %s has a configured trust anchor - secure", domain))
		}

		return ValidationResultSecure
	}

	// Get parent domain to query for DS records
	parentDomain := v.getParentDomain(domain)
	if parentDomain == "" {
		// Reached the root without a configured trust anchor: security status cannot be
		// established from the chain.
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("Domain %s has no parent and no trust anchor", domain))
		}

		return v.classifyUndetermined(ctx, domain)
	}

	// Query DS records for this domain from the parent zone
	dsResponse, err := v.queryRecords(ctx, domain, dns.TypeDS)
	if err != nil {
		// Could not reach the upstream (e.g. answering from cache after the upstream is
		// gone). Fail closed if the name lives under a trust anchor; we must not serve an
		// unsigned answer for a secured hierarchy just because we cannot reach a resolver.
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("DS query failed for %s: %v", domain, err))
		}

		return v.classifyUndetermined(ctx, domain)
	}

	// Check if DS records exist
	dsRecords, extractErr := extractTypedRecords[*dns.DS](dsResponse.Answer, dsResponse.Ns)
	if extractErr != nil {
		// No DS records - handle based on proof of absence
		return v.handleNoDSRecords(ctx, domain, parentDomain, dsResponse)
	}

	// DS records are present, but their mere presence is not proof the zone is signed: an
	// injected/forged DS could otherwise force an unsigned name to be classified secure and
	// thus SERVFAIL its (legitimately unsigned) answers. Require the DS RRset to be signed
	// by the parent zone before trusting it.
	dsRRSIG := v.findDSRRSIG(ctx, dsResponse, domain)
	if dsRRSIG == nil {
		v.logger.WarnContext(ctx, "DS records for "+domain+" are present but unsigned - not treating zone as secure")

		return v.classifyUndetermined(ctx, domain)
	}

	res := v.validateDSRecordSignature(ctx, domain, parentDomain, convertDSToRRset(dsRecords), dsRRSIG)
	if res != ValidationResultSecure {
		v.logger.WarnContext(ctx, fmt.Sprintf(
			"DS RRSIG for %s failed validation (%s) - not treating zone as secure",
			domain,
			res.String(),
		))

		return v.classifyUndetermined(ctx, domain)
	}

	// DS records exist and validate - zone is signed (secure).
	if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("Zone %s is secure (DS records exist and validate: %d)", domain, len(dsRecords)))
	}
	// Don't cache as Secure here - full validation of the answer might still fail.

	return ValidationResultSecure
}

// isUnderTrustAnchor reports whether domain, or any of its ancestors, has a trust anchor -
// including the implicit IANA root anchor installed by default. Because a validating
// resolver must hold a secure entry point to validate at all, any name below a trust anchor
// is presumed secure until an AUTHENTICATED proof of an insecure delegation (a signed
// NSEC/NSEC3 DS denial) says otherwise. Under the default configuration the root anchor is
// present, so this is true for the whole namespace - which is exactly what closes the
// unsigned-answer bypass (GHSA-x845-2f78-7v36): a forged unsigned answer can no
// longer pass merely because the attacker also strips the DS/DNSKEY chain.
func (v *Validator) isUnderTrustAnchor(domain string) bool {
	for d := dns.Fqdn(domain); d != ""; d = v.getParentDomain(d) {
		if v.trustAnchors.HasTrustAnchor(d) {
			return true
		}
	}

	return false
}

// hasTrustAnchorBelow reports whether a trust anchor covers name below signer, an ancestor of
// name. The zone of that anchor, not signer, has to sign the RRsets of name.
func (v *Validator) hasTrustAnchorBelow(signer, name string) bool {
	signer = dns.CanonicalName(signer)

	for name = dns.CanonicalName(name); name != signer && name != ""; name = v.getParentDomain(name) {
		if v.trustAnchors.HasTrustAnchor(name) {
			return true
		}
	}

	return false
}

// classifyUndetermined decides the security status when the chain status cannot be
// established (no authenticated DS proof). It fails closed - Secure, so an unsigned answer
// becomes bogus - for any name under a trust anchor (including the default root anchor),
// because a name below a secure entry point must be proven insecure by an AUTHENTICATED
// denial of existence before its unsigned answer may be trusted. Only names with no trust
// anchor anywhere in their hierarchy stay Indeterminate (the answer passes through). This is
// NOT cached: it is not derived from an authenticated proof, so a later reachable upstream
// can still establish the real status.
func (v *Validator) classifyUndetermined(ctx context.Context, domain string) ValidationResult {
	if v.isUnderTrustAnchor(domain) {
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "Zone "+domain+" status undetermined but under a trust anchor - secure (fail closed)")
		}

		return ValidationResultSecure
	}

	if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("Zone %s status indeterminate (no trust anchor in hierarchy)", domain))
	}

	return ValidationResultIndeterminate
}

// handleNoDSRecords determines zone security status when no DS records are found.
// A DS NODATA response can only downgrade a zone to insecure if it carries an
// AUTHENTICATED denial of the DS type (a signed NSEC/NSEC3 that chains to a trust
// anchor); the mere presence of NSEC/NSEC3 records is not proof.
func (v *Validator) handleNoDSRecords(
	ctx context.Context, domain, parentDomain string, dsResponse *dns.Msg,
) ValidationResult {
	hasNSEC := len(extractNSECRecords(dsResponse.Ns)) > 0
	hasNSEC3 := len(extractNSEC3Records(dsResponse.Ns)) > 0

	if hasNSEC || hasNSEC3 {
		if ttl, authenticated := v.authenticatedDSDenialTTL(ctx, domain, dsResponse); authenticated {
			// Authenticated proof that no DS exists: genuine insecure delegation.
			if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
				logger.DebugContext(ctx, fmt.Sprintf("Zone %s is insecure (authenticated NSEC/NSEC3 DS denial)", domain))
			}
			result := ValidationResultInsecure
			v.setCachedInsecureValidation(ctx, domain, ttl)

			return result
		}

		// Unauthenticated/forged denial - must NOT be trusted, and must NOT be cached.
		// Fall through and determine status from the parent zone instead.
		v.logger.WarnContext(ctx, "Unauthenticated NSEC/NSEC3 in DS response for "+domain+" - ignoring as DS denial")
	}

	// No DS and no authenticated proof of absence. Determine status from the parent.
	if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("No authenticated DS-absence proof for %s, checking parent zone", domain))
	}

	if parentDomain == "" {
		return v.classifyUndetermined(ctx, domain)
	}

	parentStatus := v.checkZoneSecurityStatus(ctx, parentDomain)
	if parentStatus == ValidationResultInsecure {
		// Below an insecure delegation - this name is also unsigned.
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("Parent zone %s is insecure, so %s is also insecure", parentDomain, domain))
		}
		result := ValidationResultInsecure
		_, ttl := v.validationCache.Get(validationCacheKey(ctx, parentDomain))
		v.setCachedInsecureValidation(ctx, domain, ttl)

		return result
	}
	if parentStatus == ValidationResultSecure {
		// Parent is secure but there is no authenticated proof that this name is an
		// insecure delegation. We cannot positively conclude from the parent alone that
		// the name itself is signed (the proof may have been stripped, or this may be a
		// forged unsigned answer), so defer to the trust-anchor-aware default: fail
		// closed only when the operator explicitly anchored this hierarchy, otherwise
		// stay indeterminate. Do NOT cache - not derived from an authenticated proof.
		if logger := v.logger; logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, "Parent zone "+parentDomain+" secure but "+domain+
				" has no authenticated DS denial - undetermined")
		}

		return v.classifyUndetermined(ctx, domain)
	}

	// No authenticated proof and no usable parent result - fall back to the
	// trust-anchor-aware default (fail closed under a trust anchor).
	return v.classifyUndetermined(ctx, domain)
}

// isAuthenticatedDSDenial reports whether dsResponse carries an authenticated proof
// (a signed NSEC/NSEC3 chaining to a trust anchor) that the DS type is absent for
// domain - i.e. a genuine insecure delegation. Mere presence of NSEC/NSEC3 is not
// sufficient; the records must be cryptographically validated.
func (v *Validator) authenticatedDSDenialTTL(
	ctx context.Context, domain string, dsResponse *dns.Msg,
) (time.Duration, bool) {
	// First require the authority section (the NSEC/NSEC3 records and their RRSIGs) to
	// cryptographically validate and chain to a trust anchor. An unsigned or forged denial
	// proves nothing and must never downgrade a zone to insecure.
	if v.validateRRsets(ctx, dsResponse.Ns, domain, dsResponse.Ns, domain) != ValidationResultSecure {
		return 0, false
	}

	// With an authenticated authority section, both an explicit NSEC/NSEC3 NODATA proof
	// (Secure) and an NSEC3 Opt-Out span covering the name (Insecure) are authenticated
	// proofs that no DS exists - i.e. a genuine insecure (unsigned) delegation. Opt-Out is
	// the standard mechanism by which signed TLDs (.com/.net/.org, ...) delegate to their
	// unsigned children, so rejecting the Insecure result would wrongly treat the bulk of
	// the unsigned Internet as bogus.
	hasNSEC := len(extractNSECRecords(dsResponse.Ns)) > 0
	proof := v.validateDSAbsenceProof(ctx, domain, dsResponse, hasNSEC)

	if proof != ValidationResultSecure && proof != ValidationResultInsecure {
		return 0, false
	}

	ttl, ok := denialProofTTL(dsResponse.Ns)

	return ttl, ok
}

func denialProofTTL(rrs []dns.RR) (time.Duration, bool) {
	signatures := extractRRSIGs(rrs)
	var ttl time.Duration
	foundProof := false
	for _, rr := range rrs {
		if rr.Header().Rrtype != dns.TypeNSEC && rr.Header().Rrtype != dns.TypeNSEC3 {
			continue
		}

		key := rrsetKey{name: dns.Fqdn(rr.Header().Name), rrType: rr.Header().Rrtype}
		var sigTTL time.Duration
		foundSignature := false
		for _, sig := range signatures {
			if sig.TypeCovered != key.rrType || dns.Fqdn(sig.Hdr.Name) != key.name {
				continue
			}
			remaining := max(time.Until(time.Unix(int64(sig.Expiration), 0)), 0)
			candidate := min(
				time.Duration(sig.Hdr.Ttl)*time.Second,
				time.Duration(sig.OrigTtl)*time.Second,
				remaining,
			)
			if !foundSignature || candidate < sigTTL {
				sigTTL = candidate
			}
			foundSignature = true
		}
		if !foundSignature {
			return 0, false
		}

		rrTTL := time.Duration(rr.Header().Ttl) * time.Second
		if !foundProof || rrTTL < ttl {
			ttl = rrTTL
		}
		if sigTTL < ttl {
			ttl = sigTTL
		}
		foundProof = true
	}

	return ttl, foundProof
}
