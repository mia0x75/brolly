package storage

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStoredTypeCodesPreserveExactStrings(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "types.db")))
	queries := []string{"A", "NS", "CNAME", "SOA", "PTR", "MX", "TXT", "AAAA", "SRV", "NAPTR", "DS", "RRSIG", "NSEC", "DNSKEY", "NSEC3", "NSEC3PARAM", "TLSA", "SVCB", "HTTPS", "AXFR", "ANY", "URI", "CAA", "", "a", "TYPE65000", "UNKNOWN", " Ä "}
	responses := []string{"RESOLVED", "CACHED", "BLOCKED", "CONDITIONAL", "CUSTOMDNS", "HOSTSFILE", "FILTERED", "NOTFQDN", "SPECIAL", "SYNTHESIZED", "REBIND", "BOGUS", "", "future", "bogus"}
	entries := make([]*QueryLogEntry, 0, len(queries)*len(responses))
	for _, query := range queries {
		for _, response := range responses {
			entries = append(entries, &QueryLogEntry{QueryType: query, ResponseType: response, Reason: "dynamic (rule: example)"})
		}
	}
	require.NoError(t, BatchInsertQueryLogs(entries))
	page, err := GetQueryLogsPage(t.Context(), "", len(entries), "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, len(entries))
	for i, want := range entries {
		got := page.Entries[len(entries)-1-i]
		require.Equal(t, want.QueryType, got.QueryType)
		require.Equal(t, want.ResponseType, got.ResponseType)
	}
	for _, query := range queries {
		if query == "" {
			continue
		}
		page, err := GetQueryLogsPage(t.Context(), "", 1000, "", "", "", query)
		require.NoError(t, err)
		require.Len(t, page.Entries, len(responses))
		for _, got := range page.Entries {
			require.Equal(t, query, got.QueryType)
		}
	}
	for _, response := range responses {
		if response == "" {
			continue
		}
		page, err := GetQueryLogsPage(t.Context(), "", 1000, "", response, "", "")
		require.NoError(t, err)
		require.Len(t, page.Entries, len(queries))
		for _, got := range page.Entries {
			require.Equal(t, response, got.ResponseType)
		}
	}
}

func TestTypeCodeMigrationPreservesFallbacks(t *testing.T) {
	conn, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "legacy-types.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), legacyLogSchema+"PRAGMA user_version=3")
	require.NoError(t, err)
	values := []string{"", "A", "AAAA", "a", "TYPE65000", "UNKNOWN", " Ä "}
	for _, value := range values {
		_, err = conn.ExecContext(t.Context(), `INSERT INTO query_logs
			(timestamp,client_ip,client_name,domain,query_type,response_type,reason,duration_ms)
			VALUES(0,'','','',?,?,'dynamic reason',0)`, value, value)
		require.NoError(t, err)
	}
	require.NoError(t, ensureSchema(conn))
	query, args, err := queryLogsPageQuery("", 100, queryLogFilter{})
	require.NoError(t, err)
	rows, err := conn.QueryContext(t.Context(), query, args...)
	require.NoError(t, err)
	entries, err := scanQueryLogRows(rows)
	require.NoError(t, err)
	require.Len(t, entries, len(values))
	for i, value := range values {
		got := entries[len(values)-1-i]
		require.Equal(t, value, got.QueryType)
		require.Equal(t, value, got.ResponseType)
	}
}
