package storage

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func TestQueryLogFilterBoundsDictionaryReads(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "filter.db")))
	logs := make([]*QueryLogEntry, 2000)
	for i := range logs {
		logs[i] = &QueryLogEntry{Domain: fmt.Sprintf("host-%03d.example", i%100)}
	}
	require.NoError(t, BatchInsertQueryLogs(logs))
	db, err := getDB()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	raw, err := db.Conn(t.Context())
	require.NoError(t, err)
	reads := 0
	require.NoError(t, raw.Raw(func(conn any) error {
		sqlite, ok := conn.(*sqlite3.SQLiteConn)
		require.True(t, ok)

		return sqlite.RegisterFunc("dictionary_read", func(value string) string {
			reads++

			return value
		}, false)
	}))
	_, err = raw.ExecContext(t.Context(), `CREATE TEMP VIEW entities AS SELECT id,dictionary_read(value) AS value FROM main.entities`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	page, err := GetQueryLogsPage(t.Context(), "", 10, "host-099", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 10)
	for _, entry := range page.Entries {
		require.Equal(t, "host-099.example", entry.Domain)
	}
	require.LessOrEqual(t, reads, 112, "read each dictionary entry once plus the bounded output page")
}
