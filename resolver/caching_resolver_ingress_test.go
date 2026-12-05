package resolver

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestCachingResolverCDCannotFill(t *testing.T) {
	for _, rcode := range []int{dns.RcodeSuccess, dns.RcodeNameError} {
		t.Run(dns.RcodeToString[rcode], func(t *testing.T) {
			calls := 0
			r := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
				calls++
				res := cacheMissAnswer(req)
				res.Res.Rcode, res.Res.CheckingDisabled = rcode, false

				return res, nil
			}})
			r.cfg.CacheTimeNegative = config.Duration(time.Minute)
			query := newRequest("cd.example.", dns.Type(dns.TypeA))
			query.Req.CheckingDisabled = true
			_, err := r.Resolve(t.Context(), query)
			require.NoError(t, err)
			require.Zero(t, r.EntryCount())
			query.Req.CheckingDisabled = false
			_, err = r.Resolve(t.Context(), query)
			require.NoError(t, err)
			require.Equal(t, 2, calls)
			query.Req.CheckingDisabled = true
			res, err := r.Resolve(t.Context(), query)
			require.NoError(t, err)
			require.Equal(t, model.ResponseTypeCACHED, res.RType)
			require.Equal(t, 2, calls)
		})
	}
}

func TestCachingResolverOnlyQueryUsesStorage(t *testing.T) {
	for _, first := range []int{dns.OpcodeQuery, dns.OpcodeNotify} {
		t.Run(dns.OpcodeToString[first], func(t *testing.T) {
			calls := 0
			r := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
				calls++

				return cacheMissAnswer(req), nil
			}})
			for _, opcode := range []int{first, dns.OpcodeQuery, dns.OpcodeNotify, dns.OpcodeQuery} {
				req := newRequest("opcode.example.", dns.Type(dns.TypeA))
				req.Req.Opcode = opcode
				_, err := r.Resolve(t.Context(), req)
				require.NoError(t, err)
			}
			want := 2
			if first == dns.OpcodeNotify {
				want = 3
			}
			require.Equal(t, want, calls)
		})
	}
}

func TestCachingResolverRejectsQuestionCounts(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		for _, count := range []int{0, 2} {
			t.Run(fmt.Sprintf("disabled=%t/count=%d", disabled, count), func(t *testing.T) {
				calls := 0
				r := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
					calls++

					return &model.Response{Res: new(dns.Msg).SetReply(req.Req)}, nil
				}})
				if disabled {
					r.cfg.MaxCachingTime = -1
				}
				req := newRequest("count.example.", dns.Type(dns.TypeA))
				req.Req.Question = make([]dns.Question, count)
				for i := range req.Req.Question {
					req.Req.Question[i] = dns.Question{Name: "count.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET}
				}
				res, err := r.Resolve(t.Context(), req)
				require.NoError(t, err)
				require.NotNil(t, res)
				require.Equal(t, dns.RcodeFormatError, res.Res.Rcode)
				require.Zero(t, calls)
				require.Zero(t, r.EntryCount())
			})
		}
	}
}

func TestCachingResolverBindsStoredQuestions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*dns.Msg)
		allowed bool
	}{
		{"wrong name", func(m *dns.Msg) { m.Question[0].Name = "other.example." }, false},
		{"wrong type", func(m *dns.Msg) { m.Question[0].Qtype = dns.TypeAAAA }, false},
		{"wrong class", func(m *dns.Msg) { m.Question[0].Qclass = dns.ClassCHAOS }, false},
		{"extra question", func(m *dns.Msg) { m.Question = append(m.Question, m.Question[0]) }, false},
		{"case folding", func(m *dns.Msg) { m.Question[0].Name = strings.ToUpper(m.Question[0].Name) }, true},
		{"empty question", func(m *dns.Msg) { m.Question = nil }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
				res := cacheMissAnswer(req)
				tc.change(res.Res)

				return res, nil
			}})
			_, err := r.Resolve(t.Context(), newRequest("bound.example.", dns.Type(dns.TypeA)))
			require.NoError(t, err)
			want := 0
			if tc.allowed {
				want = 1
			}
			require.Equal(t, want, r.EntryCount())
			packed, ttl := r.reloadCacheEntry(t.Context(), util.GenerateCacheKey(dns.Type(dns.TypeA), "bound.example"))
			if tc.allowed {
				require.NotNil(t, packed)
				require.Positive(t, ttl)
			} else {
				require.Nil(t, packed)
				require.Zero(t, ttl)
			}
		})
	}
}
