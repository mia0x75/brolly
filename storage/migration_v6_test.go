package storage

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestV6QueryLogTypeFiltersUseIndexesAndKeepPages(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "v5.db")
	require.NoError(t, InitDB(path))
	require.NoError(t, CloseDB())

	legacy, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), `DROP INDEX IF EXISTS idx_query_logs_response_type;
		DROP INDEX IF EXISTS idx_query_logs_query_type;
		PRAGMA user_version=5`)
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	require.NoError(t, InitDB(path))

	ctx := t.Context()
	entries := []*QueryLogEntry{
		{Domain: "old-a.example", QueryType: "A", ResponseType: "BOGUS"},
		{Domain: "other-aaaa.example", QueryType: "AAAA", ResponseType: "RESOLVED"},
		{Domain: "middle-a.example", QueryType: "A", ResponseType: "BOGUS"},
		{Domain: "latest-a.example", QueryType: "A", ResponseType: "BOGUS"},
	}
	require.NoError(t, BatchInsertQueryLogs(entries))
	db, err := getDB()
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		filter queryLogFilter
		index  string
	}{
		{name: "response type", filter: queryLogFilter{responseType: "BOGUS"}, index: "idx_query_logs_response_type"},
		{name: "question type", filter: queryLogFilter{questionType: "A"}, index: "idx_query_logs_query_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, args, err := queryLogsPageQuery("", 2, tc.filter)
			require.NoError(t, err)
			require.Contains(t, metricSeriesPlan(ctx, t, db, query, args), tc.index)

			page, err := GetQueryLogsPage(ctx, "", 2, tc.filter.search, tc.filter.responseType,
				tc.filter.client, tc.filter.questionType)
			require.NoError(t, err)
			require.Equal(t, []string{"latest-a.example", "middle-a.example"}, queryLogDomains(page.Entries))
			require.True(t, page.HasMore)

			page, err = GetQueryLogsPage(ctx, page.NextCursor, 2, tc.filter.search, tc.filter.responseType,
				tc.filter.client, tc.filter.questionType)
			require.NoError(t, err)
			require.Equal(t, []string{"old-a.example"}, queryLogDomains(page.Entries))
			require.False(t, page.HasMore)
		})
	}
}

func queryLogDomains(entries []*QueryLogReadEntry) []string {
	domains := make([]string, len(entries))
	for i, entry := range entries {
		domains[i] = entry.Domain
	}

	return domains
}
