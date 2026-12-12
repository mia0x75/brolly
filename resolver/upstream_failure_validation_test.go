package resolver

import (
	"strconv"
	"testing"

	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestUpstreamFailureReplyBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*dns.Msg)
		valid  bool
	}{
		{name: "matching", valid: true},
		{name: "case folding", valid: true, change: func(m *dns.Msg) { m.Question[0].Name = "HOST.EXAMPLE." }},
		{name: "empty question", valid: true, change: func(m *dns.Msg) { m.Question = nil }},
		{name: "wrong ID", change: func(m *dns.Msg) { m.Id++ }},
		{name: "wrong name", change: func(m *dns.Msg) { m.Question[0].Name = "bootstrap.example." }},
		{name: "wrong type", change: func(m *dns.Msg) { m.Question[0].Qtype = dns.TypeAAAA }},
		{name: "wrong class", change: func(m *dns.Msg) { m.Question[0].Qclass = dns.ClassCHAOS }},
		{name: "extra question", change: func(m *dns.Msg) { m.Question = append(m.Question, m.Question[0]) }},
		{name: "not a reply", change: func(m *dns.Msg) { m.Response = false }},
		{name: "wrong opcode", change: func(m *dns.Msg) { m.Opcode = dns.OpcodeStatus }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := new(dns.Msg).SetQuestion("host.example.", dns.TypeA)
			reply := new(dns.Msg).SetRcode(query, dns.RcodeServerFailure)
			if tc.change != nil {
				tc.change(reply)
			}
			require.Equal(t, tc.valid, validUpstreamResponse(query, reply))
		})
	}
}

func TestFailureForKeepsOnlyQueryAndExtendedErrors(t *testing.T) {
	query := new(dns.Msg).SetQuestion("host.example.", dns.TypeA)
	query.CheckingDisabled = true
	reply := new(dns.Msg).SetRcode(query, dns.RcodeRefused)
	reply.Authoritative, reply.AuthenticatedData, reply.Truncated = true, true, true
	reply.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeCNAME}, Target: "target.example."}}
	reply.Ns = reply.Answer
	reply.SetEdns0(1232, true)
	reply.IsEdns0().Option = []dns.EDNS0{
		&dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeProhibited, ExtraText: "MOCK_FAILURE"},
		&dns.EDNS0_COOKIE{Code: dns.EDNS0COOKIE, Cookie: "0000000000000000"},
	}
	before := reply.Copy()
	failure := failureFor(query, reply)
	require.Equal(t, query.Id, failure.Id)
	require.Equal(t, query.Question, failure.Question)
	require.Equal(t, query.CheckingDisabled, failure.CheckingDisabled)
	require.Equal(t, dns.RcodeRefused, failure.Rcode)
	require.Empty(t, failure.Answer)
	require.Empty(t, failure.Ns)
	require.False(t, failure.Authoritative || failure.AuthenticatedData || failure.Truncated)
	require.Len(t, failure.IsEdns0().Option, 1)
	util.GetEdns0Option[*dns.EDNS0_EDE](failure).ExtraText = "changed"
	require.Equal(t, before, reply)
	require.True(t, isFailure(&model.Response{Res: failure}))
}

func TestZeroIDTransportsRejectOtherWireIDs(t *testing.T) {
	for _, wireID := range []uint16{0, 4321, 4322} {
		t.Run(strconv.Itoa(int(wireID)), func(t *testing.T) {
			query := new(dns.Msg).SetQuestion("host.example.", dns.TypeA)
			query.Id = 4321
			message := new(dns.Msg).SetReply(query)
			message.Id = wireID
			packed, err := message.Pack()
			require.NoError(t, err)
			reply, err := unpackReplyWithID0(packed, query)
			if wireID != 0 {
				require.Error(t, err)
				require.Nil(t, reply)

				return
			}
			require.NoError(t, err)
			require.Equal(t, query.Id, reply.Id)
			require.Equal(t, query.Question, reply.Question)
		})
	}
}
