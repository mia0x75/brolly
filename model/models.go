package model

//go:generate go tool go-enum -f=$GOFILE --marshal --names
import (
	"errors"
	"net"
	"time"

	"github.com/miekg/dns"
)

// ResponseType represents the type of the response ENUM(
// RESOLVED // the response was resolved by the external upstream resolver
// CACHED // the response was resolved from cache
// BLOCKED // the query was blocked
// CONDITIONAL // the query was resolved by the conditional upstream resolver
// CUSTOMDNS // the query was resolved by a custom rule
// HOSTSFILE // the query was resolved by looking up the hosts file
// FILTERED // the query was filtered by query type
// NOTFQDN // the query was filtered as it is not fqdn conform
// SPECIAL // the query was resolved by the special use domain name resolver
// SYNTHESIZED // the response was synthesized by DNS64
// REBIND // the answer was blocked by the DNS rebinding protection
// BOGUS // the answer failed DNSSEC validation
// )
type ResponseType int

func (t ResponseType) ToExtendedErrorCode() uint16 {
	switch t {
	case ResponseTypeRESOLVED:
		return dns.ExtendedErrorCodeOther
	case ResponseTypeCACHED:
		return dns.ExtendedErrorCodeCachedError
	case ResponseTypeCONDITIONAL:
		return dns.ExtendedErrorCodeForgedAnswer
	case ResponseTypeCUSTOMDNS:
		return dns.ExtendedErrorCodeForgedAnswer
	case ResponseTypeHOSTSFILE:
		return dns.ExtendedErrorCodeForgedAnswer
	case ResponseTypeNOTFQDN:
		return dns.ExtendedErrorCodeBlocked
	case ResponseTypeBLOCKED:
		return dns.ExtendedErrorCodeBlocked
	// RFC 8914: "Blocked" is blocking due to an internal security policy of the
	// operator, "Filtered" is blocking requested by the client. Rebinding
	// protection is operator policy, so it reports as Blocked.
	case ResponseTypeREBIND:
		return dns.ExtendedErrorCodeBlocked
	// Precise validation errors are preserved by EDEResolver; this is the fallback code.
	case ResponseTypeBOGUS:
		return dns.ExtendedErrorCodeDNSBogus
	case ResponseTypeFILTERED:
		return dns.ExtendedErrorCodeFiltered
	case ResponseTypeSPECIAL:
		return dns.ExtendedErrorCodeFiltered
	case ResponseTypeSYNTHESIZED:
		return dns.ExtendedErrorCodeForgedAnswer
	default:
		return dns.ExtendedErrorCodeOther
	}
}

// RuleMatch identifies one configured source of a matching list rule.
type RuleMatch struct {
	ListType, Group, Rule, RuleType, Source string
}

const ReasonUpstreamZeroIP = "UPSTREAM ZERO IP"

// ResponseDiagnostics contains details used by management query output.
type ResponseDiagnostics struct {
	Upstream string
	Matches  []RuleMatch
}

// Response represents the response of a DNS query
type Response struct {
	Res         *dns.Msg
	Diagnostics *ResponseDiagnostics
	// Reason is the reason for the response; a blocked one names the matched rule
	Reason string
	// ReasonLabel is the low-cardinality form of Reason for logging: a blocked
	// response's Reason names the matched rule, the label only the groups
	ReasonLabel string
	RType       ResponseType
}

// AddRuleMatches attaches rule provenance without allocating for ordinary queries.
func (r *Response) AddRuleMatches(matches []RuleMatch) {
	if len(matches) == 0 {
		return
	}
	if r.Diagnostics == nil {
		r.Diagnostics = &ResponseDiagnostics{}
	}
	r.Diagnostics.Matches = append(r.Diagnostics.Matches, matches...)
}

func (r *Response) SetUpstream(upstream string) {
	if upstream == "" {
		return
	}
	if r.Diagnostics == nil {
		r.Diagnostics = &ResponseDiagnostics{}
	}
	r.Diagnostics.Upstream = upstream
}

// ErrRateLimited marks a query dropped by the rate limiter.
var ErrRateLimited = errors.New("client rate-limited")

// RequestProtocol represents the server protocol ENUM(
// TCP // is the TCP protocol
// UDP // is the UDP protocol
// )
type RequestProtocol uint8

// Request represents client's DNS request
type Request struct {
	ClientIP        net.IP
	RequestClientID string
	Protocol        RequestProtocol
	ClientNames     []string
	Req             *dns.Msg
	RequestTS       time.Time
	// Retrying validation must bypass the cached reply that failed it.
	AskedAgain bool
	// Only management queries need rule provenance.
	Diagnostics bool
	// HasLocalRecords marks a known local name whose negative answer must not be NXDOMAIN.
	HasLocalRecords bool
	// FromHTTP prevents a local reverse proxy from being treated as a DNS liveness probe.
	FromHTTP bool
}
