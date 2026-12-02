package server

import (
	"strings"
	"testing"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestClientQueryResponseRespectsUDPPayloadLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		protocol  model.RequestProtocol
		ednsSize  uint16
		maxSize   int
		truncated bool
	}{
		{name: "UDP EDNS maximum", protocol: model.RequestProtocolUDP, ednsSize: 65535, maxSize: 65507, truncated: true},
		{name: "UDP transport maximum", protocol: model.RequestProtocolUDP, ednsSize: 65507, maxSize: 65507, truncated: true},
		{name: "UDP smaller advertisement", protocol: model.RequestProtocolUDP, ednsSize: 1232, maxSize: 1232, truncated: true},
		{name: "TCP EDNS maximum", protocol: model.RequestProtocolTCP, ednsSize: 65535, maxSize: 65535},
		{name: "TCP ignores UDP advertisement", protocol: model.RequestProtocolTCP, ednsSize: 512, maxSize: 65535},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			query := new(dns.Msg).SetQuestion("large.example.", dns.TypeTXT)
			query.SetEdns0(tc.ednsSize, false)
			response := largeClientResponse(query)
			original, err := response.Pack()
			require.NoError(t, err)
			require.Greater(t, len(original), 65507)
			require.LessOrEqual(t, len(original), 65535)
			newClientQuery(&model.Request{Req: query, Protocol: tc.protocol}).normalizeResponse(response)
			wire, err := response.Pack()
			require.NoError(t, err)
			require.LessOrEqual(t, len(wire), tc.maxSize)
			require.Equal(t, tc.truncated, response.Truncated)
			require.Equal(t, query.Id, response.Id)
			if !tc.truncated {
				require.Len(t, response.Answer, 1)
			}
		})
	}
}

func largeClientResponse(query *dns.Msg) *dns.Msg {
	response := new(dns.Msg).SetReply(query)
	texts := make([]string, 256)
	for i := range texts {
		texts[i] = strings.Repeat("x", 255)
	}
	texts[255] = strings.Repeat("x", 180)
	response.Answer = []dns.RR{&dns.TXT{
		Hdr: dns.RR_Header{Name: "large.example.", Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60},
		Txt: texts,
	}}
	response.SetEdns0(dns.DefaultMsgSize, false)
	response.Compress = true

	return response
}
