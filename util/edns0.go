package util

import (
	"fmt"
	"slices"

	"github.com/miekg/dns"
)

// EDNS0Option is an interface for all EDNS0 options as type constraint for generics.
type EDNS0Option interface {
	*dns.EDNS0_SUBNET | *dns.EDNS0_EDE | *dns.EDNS0_LOCAL | *dns.EDNS0_NSID | *dns.EDNS0_COOKIE | *dns.EDNS0_UL |
		*dns.EDNS0_PADDING
	Option() uint16
}

// PadEdns0 pads a message with an OPT record to the next block boundary, up to limit.
func PadEdns0(msg *dns.Msg, block, limit int) {
	const optionHeaderSize = 4

	opt := msg.IsEdns0()
	if opt == nil || block <= 0 || msg.Len()+optionHeaderSize > limit {
		return
	}

	padding := (block - (msg.Len()+optionHeaderSize)%block) % block
	paddingLen := min(padding, limit-msg.Len()-optionHeaderSize)
	opt.Option = append(opt.Option, &dns.EDNS0_PADDING{Padding: make([]byte, paddingLen)})
}

// HasMultipleOptRecords reports whether a message has more than one OPT record.
func HasMultipleOptRecords(msg *dns.Msg) bool {
	count := 0
	for _, rr := range msg.Extra {
		if rr.Header().Rrtype == dns.TypeOPT {
			count++
		}
	}

	return count > 1
}

// HasMultipleEdns0Options reports whether the OPT record contains more than one option of type T.
func HasMultipleEdns0Options[T EDNS0Option](msg *dns.Msg) bool {
	opt := msg.IsEdns0()
	if opt == nil {
		return false
	}

	var target T
	count := 0
	for _, option := range opt.Option {
		if option.Option() == target.Option() {
			count++
			if count > 1 {
				return true
			}
		}
	}

	return false
}

// RemoveEdns0Record removes the OPT record from the Extra section of the given message.
// If the OPT record is removed, true will be returned.
func RemoveEdns0Record(msg *dns.Msg) bool {
	if msg == nil || msg.IsEdns0() == nil {
		return false
	}

	for i, rr := range msg.Extra {
		if rr.Header().Rrtype == dns.TypeOPT {
			msg.Extra = slices.Delete(msg.Extra, i, i+1)

			return true
		}
	}

	return false
}

// The EDNS0 option codes of the IANA registry that have an RFC and no name in miekg/dns
const (
	edns0Chain          uint16 = 13
	Edns0KeyTag         uint16 = 14
	edns0MQTypeQuery    uint16 = 20
	edns0MQTypeResponse uint16 = 21
)

// HasEdns0OptionRFC reports whether the EDNS0 option with the given code has an RFC, which
// then says what a resolver does with it: the codes 1 to 3, 5 to 15 and 18 to 21 of the IANA
// registry "DNS EDNS0 Option Codes (OPT)".
func HasEdns0OptionRFC(code uint16) bool {
	switch code {
	case dns.EDNS0LLQ, dns.EDNS0UL, dns.EDNS0NSID, dns.EDNS0DAU, dns.EDNS0DHU, dns.EDNS0N3U, dns.EDNS0SUBNET,
		dns.EDNS0EXPIRE, dns.EDNS0COOKIE, dns.EDNS0TCPKEEPALIVE, dns.EDNS0PADDING, edns0Chain, Edns0KeyTag,
		dns.EDNS0EDE, dns.EDNS0REPORTING, dns.EDNS0ZONEVERSION, edns0MQTypeQuery, edns0MQTypeResponse:
		return true
	}

	return false
}

// ForwardsEdns0QueryOption reports whether the RFC of the EDNS0 option with the given code has
// a resolver send a client's option on with a query of type qtype: DAU, DHU and N3U (RFC 6975
// §4.2) and, with a DNSKEY query, the key tag (RFC 8145 §4.2).
func ForwardsEdns0QueryOption(code, qtype uint16) bool {
	switch code {
	case dns.EDNS0DAU, dns.EDNS0DHU, dns.EDNS0N3U:
		return true
	case Edns0KeyTag:
		return qtype == dns.TypeDNSKEY
	}

	return false
}

// ForwardsEdns0ReplyOption reports whether the RFC of the EDNS0 option with the given code lets
// a resolver pass the information of a server's reply on to its client: extended DNS errors
// (RFC 8914 §3).
func ForwardsEdns0ReplyOption(code uint16) bool {
	return code == dns.EDNS0EDE
}

// KeepEdns0Options removes from the OPT record of the given message every option whose code
// keep does not report. The OPT record itself is kept.
func KeepEdns0Options(msg *dns.Msg, keep func(code uint16) bool) {
	if msg == nil {
		return
	}

	opt := msg.IsEdns0()
	if opt == nil {
		return
	}

	opt.Option = slices.DeleteFunc(opt.Option, func(o dns.EDNS0) bool { return !keep(o.Option()) })
}

// GetEdns0Option returns the option with the given code from the OPT record in the
// Extra section of the given message.
// If the option is not found, nil will be returned.
func GetEdns0Option[T EDNS0Option](msg *dns.Msg) T {
	if msg == nil {
		return nil
	}

	opt := msg.IsEdns0()
	if opt == nil {
		return nil
	}

	var t T

	for _, o := range opt.Option {
		if o.Option() == t.Option() {
			t, ok := o.(T)
			if !ok {
				panic(fmt.Errorf("dns option with code %d is not of type %T", t.Option(), t))
			}

			return t
		}
	}

	return nil
}

// RemoveEdns0OptionKeepRecord removes the option according to the given type from the OPT record
// in the Extra section of the given message, keeping the OPT record itself even when it becomes
// empty: on a request its header still carries the DO bit and the UDP buffer size the client
// advertised, and a response to an EDNS0 query must have one (RFC 6891 section 6.1.1).
// If the option is successfully removed, true will be returned.
func RemoveEdns0OptionKeepRecord[T EDNS0Option](msg *dns.Msg) bool {
	if msg == nil {
		return false
	}

	opt := msg.IsEdns0()
	if opt == nil {
		return false
	}

	var t T
	before := len(opt.Option)
	opt.Option = slices.DeleteFunc(opt.Option, func(option dns.EDNS0) bool {
		return option.Option() == t.Option()
	})

	return len(opt.Option) < before
}

// edns0Record returns the OPT record of msg, which gets one if it has none
func edns0Record(msg *dns.Msg) *dns.OPT {
	optRecord := msg.IsEdns0()

	if optRecord == nil {
		optRecord = new(dns.OPT)
		optRecord.Hdr.Name = "."
		optRecord.Hdr.Rrtype = dns.TypeOPT
		msg.Extra = append(msg.Extra, optRecord)
	}

	return optRecord
}

// AddEdns0Option adds the given option to the OPT record of the given message, beside every
// option that the record has, also one of its code: a message may have more than one extended
// DNS error (RFC 8914 §3). If the option is added, true will be returned.
func AddEdns0Option(msg *dns.Msg, opt dns.EDNS0) bool {
	if msg == nil || opt == nil {
		return false
	}

	optRecord := edns0Record(msg)
	optRecord.Option = append(slices.Clip(optRecord.Option), opt)

	return true
}

// SetEdns0Option adds the given option to the OPT record in the Extra section of the
// given message.
// If the option already exists, it will be replaced.
// If the option is successfully set, true will be returned.
func SetEdns0Option(msg *dns.Msg, opt dns.EDNS0) bool {
	if msg == nil || opt == nil {
		return false
	}

	optRecord := edns0Record(msg)

	newOpts := make([]dns.EDNS0, 0, len(optRecord.Option)+1)

	for _, o := range optRecord.Option {
		if o.Option() != opt.Option() {
			newOpts = append(newOpts, o)
		}
	}

	newOpts = append(newOpts, opt)
	optRecord.Option = newOpts

	return true
}
