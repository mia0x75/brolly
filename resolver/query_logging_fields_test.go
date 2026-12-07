package resolver

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/querylog"
	"github.com/mia0x75/brolly/storage"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestLogFieldSelectionKeepsResponseClassification(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	writer, err := querylog.NewAsyncLogWriter(t.Context(), filepath.Join(t.TempDir(), "queries.db"),
		config.QueryLogRetention{}, time.Hour, 100)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	logging := &QueryLoggingResolver{configurable: withConfig(&config.QueryLog{
		Fields: []config.QueryLogField{config.QueryLogFieldClientIP, config.QueryLogFieldQuestion},
	})}
	request := newRequestWithClient("fields.example.", dns.Type(dns.TypeA), "192.0.2.1", "device")
	for _, rtype := range []model.ResponseType{
		model.ResponseTypeBLOCKED, model.ResponseTypeCACHED, model.ResponseTypeRESOLVED, model.ResponseTypeCUSTOMDNS,
	} {
		entry := logging.createLogEntry(request, &model.Response{RType: rtype, Res: new(dns.Msg)}, time.Now(), 0, true)
		require.Empty(t, entry.ResponseType)
		require.Empty(t, entry.ResponseReason)
		writer.Write(entry)
	}
	require.NoError(t, writer.Close())
	stats, err := storage.GetGlobalStats(storage.GranularityAllTime, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(4), stats.Total)
	require.Equal(t, uint64(1), stats.Blocked)
	require.Equal(t, uint64(1), stats.Cached)
	require.Equal(t, uint64(1), stats.Forwarded)
	require.Equal(t, uint64(1), stats.Local)
	require.Zero(t, stats.Other)
	page, err := storage.GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 4)
	for _, entry := range page.Entries {
		require.Empty(t, entry.ResponseType)
		require.Empty(t, entry.Reason)
	}
}
