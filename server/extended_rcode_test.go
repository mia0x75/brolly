package server

import (
	"testing"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
)

func TestNormalizeExtendedRcode(t *testing.T) {
	message := &dns.Msg{Rcode: dns.RcodeBadCookie}
	message.SetEdns0(1232, false)
	response := &model.Response{Res: message}

	normalizeExtendedRcode(response)

	if response.Res.Rcode != dns.RcodeServerFailure {
		t.Fatalf("RCODE = %d, want SERVFAIL", response.Res.Rcode)
	}
	if _, err := response.Res.Pack(); err != nil {
		t.Fatalf("SERVFAIL response cannot be packed: %v", err)
	}
}

func TestMultipleOPTRecordsProduceFORMERR(t *testing.T) {
	request := new(dns.Msg)
	request.SetQuestion("example.com.", dns.TypeA)
	request.SetEdns0(1232, false)
	request.Extra = append(request.Extra, dns.Copy(request.IsEdns0()))

	response := rejectedMultipleOPTReply(request)

	if response.Rcode != dns.RcodeFormatError {
		t.Fatalf("RCODE = %d, want FORMERR", response.Rcode)
	}
	if len(response.Extra) != 1 || response.IsEdns0() == nil {
		t.Fatalf("reply has %d additional records, want one OPT record", len(response.Extra))
	}
}
