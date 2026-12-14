package resolver

import (
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/resolver/dnssec"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDNSSECDiagnosticPrivacy(t *testing.T) {
	util.LogPrivacy.Store(true)
	t.Cleanup(func() { util.LogPrivacy.Store(false) })
	logger, recorder := log.NewMockLogger()
	request := newRequest("private-query.example.", dns.Type(dns.TypeA))
	r := new(DNSSECResolver)
	response, err := r.failed(t.Context(), logger, request, &askedQuery{}, dnssec.Verdict{
		RanOut: true, EDE: dns.ExtendedErrorCodeDNSBogus, Text: "failed at private-signer.example.",
	})
	require.NoError(t, err)
	ede := util.GetEdns0Option[*dns.EDNS0_EDE](response.Res)
	require.Contains(t, ede.ExtraText, "private-signer.example.")
	require.NotContains(t, logReason(response.Reason, response.ReasonLabel), "private-signer")
	fields, err := json.Marshal(log.RecordFields(recorder.LastRecord()))
	require.NoError(t, err)
	require.NotContains(t, string(fields), "private-query")
	require.NotContains(t, string(fields), "private-signer")
}

func TestPrefetchFailureDiagnosticPrivacy(t *testing.T) {
	util.LogPrivacy.Store(true)
	t.Cleanup(func() { util.LogPrivacy.Store(false) })
	logger, recorder := log.NewMockLogger()
	ctx, _ := log.NewCtx(t.Context(), logger)
	r, err := NewCachingResolver(ctx, config.Caching{}, config.DNSSEC{})
	require.NoError(t, err)
	upstream := NewMockChainedResolver(t)
	upstream.EXPECT().GetNext().Return(nil)
	upstream.EXPECT().Resolve(mock.Anything, mock.Anything).Return(nil, errors.New("lookup private-signer.example. failed"))
	r.next = upstream
	value, ttl := r.reloadCacheEntry(ctx, util.GenerateCacheKey(dns.Type(dns.TypeA), "private-query.example"))
	require.Nil(t, value)
	require.Zero(t, ttl)
	record := recorder.LastRecord()
	require.Equal(t, slog.LevelDebug, record.Level)
	require.Equal(t, "can't prefetch", record.Message)
	fields, err := json.Marshal(log.RecordFields(record))
	require.NoError(t, err)
	output := record.Message + string(fields)
	require.NotContains(t, output, "private-query")
	require.NotContains(t, output, "private-signer")
}
