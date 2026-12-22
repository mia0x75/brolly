package server

import (
	"crypto/tls"
	"testing"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
)

type paddingTestWriter struct {
	state *tls.ConnectionState
}

func (w paddingTestWriter) WriteMsg(*dns.Msg) error { return nil }

func (w paddingTestWriter) ConnectionState() *tls.ConnectionState { return w.state }

func TestPaddedResponseIsLimitedToEncryptedDNSSize(t *testing.T) {
	request := new(dns.Msg)
	request.SetQuestion("example.com.", dns.TypeA)
	request.SetEdns0(600, false)
	request.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_PADDING{}}

	if got := paddedResponseLimit(paddingTestWriter{state: new(tls.ConnectionState)}, request); got != 600 {
		t.Fatalf("DoT padding limit = %d, want 600", got)
	}
	if got := paddedResponseLimit(paddingTestWriter{}, request); got != 0 {
		t.Fatalf("unencrypted DNS padding limit = %d, want 0", got)
	}
	if got := paddedResponseLimit(httpMsgWriter{encrypted: true}, request); got != dns.MaxMsgSize {
		t.Fatalf("DoH padding limit = %d, want %d", got, dns.MaxMsgSize)
	}
	if got := paddedResponseLimit(httpMsgWriter{}, request); got != 0 {
		t.Fatalf("plain HTTP padding limit = %d, want 0", got)
	}

	query := newClientQuery(&model.Request{Req: request, Protocol: model.RequestProtocolTCP})
	query.padTo = 468
	response := new(dns.Msg).SetReply(request)
	query.normalizeResponse(response)
	if response.Len() != 468 {
		t.Fatalf("padded response length = %d, want 468", response.Len())
	}
}
