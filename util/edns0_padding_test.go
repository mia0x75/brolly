package util

import (
	"testing"

	"github.com/miekg/dns"
)

func TestPadEdns0RoundsUpWithinLimit(t *testing.T) {
	msg := new(dns.Msg)
	msg.SetEdns0(1232, false)

	PadEdns0(msg, 128, 1232)

	packed, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if len(packed) != 128 {
		t.Fatalf("padded message length = %d, want 128", len(packed))
	}
	padding := GetEdns0Option[*dns.EDNS0_PADDING](msg)
	if padding == nil || len(padding.Padding) != 101 {
		t.Fatalf("padding = %#v, want 101 zero bytes", padding)
	}
}

func TestPadEdns0LeavesMessageWhenPaddingCannotFit(t *testing.T) {
	msg := new(dns.Msg)
	msg.SetEdns0(1232, false)
	msg.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_LOCAL{Code: dns.EDNS0LOCALSTART, Data: make([]byte, 1232-12-11-4-1)}}

	PadEdns0(msg, 128, 1232)

	if GetEdns0Option[*dns.EDNS0_PADDING](msg) != nil {
		t.Fatal("message got padding although its option does not fit")
	}
}
