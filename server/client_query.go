package server

import (
	"net/netip"
	"strings"

	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
)

// clientQuery holds the properties of a query as the client itself sent it.
//
// The resolver chain mutates request.Req in place: ECS, DNSSEC and the upstream EDNS0 buffer floor
// may add or enlarge an OPT record the client never sent, and the DNSSEC resolver overwrites the DO
// bit because a validating resolver must always query upstream with DO set (RFC 4035 §3.2.1). The
// properties the response has to be normalized against are therefore captured before resolution
// starts, and applied afterwards by normalizeResponse.
type clientQuery struct {
	id          uint16
	opcode      int
	question    dns.Question
	hasQuestion bool

	// maxResponseSize is the largest response the client accepts, derived from its own EDNS0
	// buffer size rather than the buffer the chain advertised upstream.
	maxResponseSize int

	// hadEdns0 records whether the query carried an OPT record.
	hadEdns0 bool

	// wantsDNSSEC is the state of the EDNS0 DO bit in the query.
	wantsDNSSEC bool

	// wantsAD records whether the client signalled interest in the AD bit, by setting AD in the
	// query (RFC 6840 §5.7) or by setting DO, which counts as the same signal (§5.8).
	wantsAD bool

	// recursionDesired is the state of the RD bit in the query.
	recursionDesired bool

	// checkingDisabled is the client's CD bit, echoed per RFC 4035 §3.2.2.
	checkingDisabled bool

	// qType is the QTYPE of the query, which drives the "explicitly requested" exception when
	// DNSSEC records are stripped. Zero when the query carries no question at all.
	qType uint16
	padTo int
	ecs   *dns.EDNS0_SUBNET
}

func newClientQuery(request *model.Request) clientQuery {
	opt := request.Req.IsEdns0()
	do := opt != nil && opt.Do()

	// like every other resolver in the chain, only the first question is considered
	var question dns.Question
	if len(request.Req.Question) > 0 {
		question = request.Req.Question[0]
	}

	var ecs *dns.EDNS0_SUBNET
	if option := util.GetEdns0Option[*dns.EDNS0_SUBNET](request.Req); option != nil {
		optionCopy := *option
		ecs = &optionCopy
	}

	return clientQuery{
		id:               request.Req.Id,
		opcode:           request.Req.Opcode,
		question:         question,
		hasQuestion:      len(request.Req.Question) > 0,
		maxResponseSize:  getMaxResponseSize(request),
		hadEdns0:         opt != nil,
		wantsDNSSEC:      do,
		wantsAD:          do || request.Req.AuthenticatedData,
		recursionDesired: request.Req.RecursionDesired,
		checkingDisabled: request.Req.CheckingDisabled,
		qType:            question.Qtype,
		ecs:              ecs,
	}
}

func (q clientQuery) asked(res *dns.Msg) bool {
	if res == nil {
		return false
	}
	if !q.hasQuestion {
		return len(res.Question) == 0
	}
	if len(res.Question) != 1 {
		return false
	}
	question := res.Question[0]

	return question.Qtype == q.question.Qtype && question.Qclass == q.question.Qclass &&
		strings.EqualFold(question.Name, q.question.Name)
}

func (q clientQuery) failureReply() *dns.Msg {
	res := new(dns.Msg)
	res.Rcode = dns.RcodeServerFailure
	if q.hasQuestion {
		res.Question = []dns.Question{q.question}
	}
	q.normalizeResponse(res)

	return res
}

// normalizeResponse adapts res to the query the client actually sent. It is the last step before
// the response goes on the wire.
func (q clientQuery) normalizeResponse(res *dns.Msg) {
	res.Id = q.id
	res.Response = true
	res.Opcode = q.opcode
	res.Zero = false
	res.RecursionDesired = q.recursionDesired
	if q.hasQuestion && q.asked(res) {
		res.Question[0] = q.question
	}
	res.RecursionAvailable = true
	res.CheckingDisabled = q.checkingDisabled

	if !q.wantsAD {
		// RFC 6840 §5.8: only report authenticated data to a client that asked for it by setting
		// DO or AD. The DNSSEC resolver sets AD on every response it validates, without knowing
		// what the client asked for.
		res.AuthenticatedData = false
	}

	if !q.wantsDNSSEC {
		// RFC 4035 §3.2.1: the DNSSEC records the chain requested upstream on the client's behalf
		// are for us to validate with, not for the client to receive. Stub resolvers may reject a
		// response carrying RRs they never asked for. Runs before Truncate, so stripping them can
		// keep a signed answer under the client's buffer size instead of truncating it.
		util.StripDNSSECRecords(res, q.qType)
	}

	if !q.hadEdns0 {
		// don't return an OPT record to a client that didn't use EDNS0 (RFC 6891 section 7)
		util.RemoveEdns0Record(res)
	} else if opt := res.IsEdns0(); opt != nil {
		// Hop-scoped EDNS options from an upstream are not meaningful to the client.
		util.RemoveEdns0HopOptions(res)
		q.normalizeECS(res)

		// RFC 3225 §3: the DO bit of the query is copied into the response
		opt.SetDo(q.wantsDNSSEC)

		// Not every OPT reaching this point is the upstream's: util.SetEdns0Option, which the EDE
		// resolver uses to annotate cache hits and blocked answers, builds one without a class
		// field. RFC 6891 §6.2.4 makes a peer read that zero as 512 and shrink its buffer to match.
		if opt.UDPSize() == 0 {
			opt.SetUDPSize(dns.DefaultMsgSize)
		}
	} else {
		// RFC 6891 §6.1.1: a response to an EDNS0 query must carry an OPT record. Cache hits
		// are served from bytes packed without one; resolvers such as systemd-resolved read
		// its absence as a server without EDNS0 support and downgrade.
		res.SetEdns0(dns.DefaultMsgSize, q.wantsDNSSEC)
	}

	res.Truncate(q.maxResponseSize)

	// Truncate disables compression when the message fits uncompressed. Compress anyway: some
	// stub resolvers drop uncompressed answers, and a forwarder may relay this to a smaller client.
	res.Compress = true
	if q.padTo > 0 {
		util.PadEdns0(res, responsePaddingBlockSize, q.padTo)
	}
}

func (q clientQuery) normalizeECS(res *dns.Msg) {
	answered := util.GetEdns0Option[*dns.EDNS0_SUBNET](res)
	if q.ecs == nil {
		if answered != nil {
			util.RemoveEdns0OptionKeepRecord[*dns.EDNS0_SUBNET](res)
		}

		return
	}

	ecs := *q.ecs
	ecs.SourceScope = responseEcsScope(q.ecs, answered)
	util.SetEdns0Option(res, &ecs)
}

func responseEcsScope(asked, answered *dns.EDNS0_SUBNET) uint8 {
	if asked.SourceNetmask == 0 || answered == nil || answered.SourceScope == 0 {
		return 0
	}
	if (asked.Family != 1 && asked.Family != 2) || asked.Family != answered.Family ||
		answered.SourceScope > asked.SourceNetmask ||
		answered.SourceScope > answered.SourceNetmask {
		return asked.SourceNetmask
	}

	askedAddress, askedOK := netip.AddrFromSlice(asked.Address)
	answeredAddress, answeredOK := netip.AddrFromSlice(answered.Address)
	if !askedOK || !answeredOK {
		return asked.SourceNetmask
	}
	if asked.Family == 1 {
		askedAddress = askedAddress.Unmap()
		answeredAddress = answeredAddress.Unmap()
	}
	if (asked.Family == 1 && (!askedAddress.Is4() || !answeredAddress.Is4())) ||
		(asked.Family == 2 && (!askedAddress.Is6() || !answeredAddress.Is6())) {
		return asked.SourceNetmask
	}

	askedNetwork, err := askedAddress.Prefix(int(answered.SourceScope))
	if err != nil {
		return asked.SourceNetmask
	}
	answeredNetwork, err := answeredAddress.Prefix(int(answered.SourceScope))
	if err != nil || askedNetwork.Masked() != answeredNetwork.Masked() {
		return asked.SourceNetmask
	}

	return answered.SourceScope
}

const responsePaddingBlockSize = 468

// IPv4 headers leave at most 65507 bytes for a UDP payload.
const maxUDPResponseSize = 65507

// For TCP returns 64k.
// For UDP returns the smaller of the EDNS size and the transport limit, or 512 without EDNS.
func getMaxResponseSize(req *model.Request) int {
	if req.Protocol == model.RequestProtocolTCP {
		return dns.MaxMsgSize
	}

	edns := req.Req.IsEdns0()
	if edns != nil && edns.UDPSize() > 0 {
		return min(int(edns.UDPSize()), maxUDPResponseSize)
	}

	return dns.MinMsgSize
}
