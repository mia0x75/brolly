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

// miekg/dns does not name these registered EDNS option codes.
const (
	edns0Chain         uint16 = 13
	edns0ReportChannel uint16 = 18
	edns0ZoneVersion   uint16 = 19
)

func isEdns0HopOption(code uint16) bool {
	switch code {
	case dns.EDNS0LLQ, dns.EDNS0NSID, dns.EDNS0EXPIRE, dns.EDNS0COOKIE,
		dns.EDNS0TCPKEEPALIVE, dns.EDNS0PADDING, edns0Chain, edns0ReportChannel, edns0ZoneVersion:
		return true
	default:
		return false
	}
}

// RemoveEdns0HopOptions drops EDNS options scoped to one network hop, keeping
// query options and the OPT record's UDP size and DNSSEC flag.
func RemoveEdns0HopOptions(msg *dns.Msg) {
	if msg == nil {
		return
	}
	if opt := msg.IsEdns0(); opt != nil {
		opt.Option = slices.DeleteFunc(opt.Option, func(option dns.EDNS0) bool {
			return isEdns0HopOption(option.Option())
		})
	}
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

// SetEdns0Option adds the given option to the OPT record in the Extra section of the
// given message.
// If the option already exists, it will be replaced.
// If the option is successfully set, true will be returned.
func SetEdns0Option(msg *dns.Msg, opt dns.EDNS0) bool {
	if msg == nil || opt == nil {
		return false
	}

	optRecord := msg.IsEdns0()

	if optRecord == nil {
		optRecord = new(dns.OPT)
		optRecord.Hdr.Name = "."
		optRecord.Hdr.Rrtype = dns.TypeOPT
		msg.Extra = append(msg.Extra, optRecord)
	}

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
