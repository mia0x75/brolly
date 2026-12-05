package server

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestServerRejectsQuestionCounts(t *testing.T) {
	for _, count := range []int{0, 2} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			srv := &Server{cfg: &config.Config{}, queryResolver: resolver.NewMockChainedResolver(t)}
			msg := new(dns.Msg).SetQuestion("host.example.", dns.TypeA)
			msg.Question = make([]dns.Question, count)
			for i := range msg.Question {
				msg.Question[i] = dns.Question{Name: "host.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET}
			}
			res, err := srv.resolve(t.Context(), &model.Request{Req: msg})
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Equal(t, dns.RcodeFormatError, res.Res.Rcode)
		})
	}
}

func TestDoHNativeHeaderRefusals(t *testing.T) {
	for _, tc := range []struct {
		name          string
		header        dns.Header
		status, rcode int
	}{
		{"two questions", dns.Header{Qdcount: 2}, http.StatusOK, dns.RcodeFormatError},
		{"no questions", dns.Header{}, http.StatusOK, dns.RcodeFormatError},
		{"answers", dns.Header{Qdcount: 1, Ancount: 2}, http.StatusOK, dns.RcodeFormatError},
		{"authority", dns.Header{Qdcount: 1, Nscount: 2}, http.StatusOK, dns.RcodeFormatError},
		{"additional", dns.Header{Qdcount: 1, Arcount: 3}, http.StatusOK, dns.RcodeFormatError},
		{"unsupported opcode", dns.Header{Bits: dns.OpcodeUpdate << 11, Qdcount: 1}, http.StatusOK, dns.RcodeNotImplemented},
		{"response", dns.Header{Bits: 1 << 15, Qdcount: 1}, http.StatusBadRequest, 0},
		{"accepted malformed", dns.Header{Qdcount: 1}, http.StatusBadRequest, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tc.header.Id = 1234
			require.NoError(t, binary.Write(&buf, binary.BigEndian, tc.header))
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(method, func(t *testing.T) {
					srv := &Server{queryResolver: resolver.NewMockChainedResolver(t)}
					raw := buf.Bytes()
					req := httptest.NewRequestWithContext(t.Context(), method, "/dns-query?dns="+base64.RawURLEncoding.EncodeToString(raw), bytes.NewReader(raw))
					req.Header.Set(contentTypeHeader, dnsContentType)
					rec := httptest.NewRecorder()
					if method == http.MethodGet {
						srv.dohGetRequestHandler(rec, req)
					} else {
						srv.dohPostRequestHandler(rec, req)
					}
					require.Equal(t, tc.status, rec.Code)
					if tc.status != http.StatusOK {
						return
					}
					reply := new(dns.Msg)
					require.NoError(t, reply.Unpack(rec.Body.Bytes()))
					require.Equal(t, 12, rec.Body.Len())
					require.Equal(t, tc.rcode, reply.Rcode)
					require.Equal(t, tc.header.Id, reply.Id)
					require.True(t, reply.Response)
					require.Equal(t, dnsContentType, rec.Header().Get(contentTypeHeader))
					require.Equal(t, "private, max-age=0", rec.Header().Get(cacheControlHeader))
				})
			}
		})
	}
}
