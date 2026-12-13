package storage

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkQueryLogsSearch(b *testing.B) {
	resetStorageState()
	b.Cleanup(resetStorageState)
	require.NoError(b, InitDB(filepath.Join(b.TempDir(), "search.db")))
	entries := make([]*QueryLogEntry, 10000)
	for i := range entries {
		entries[i] = &QueryLogEntry{
			Domain:     fmt.Sprintf("host-%03d.example", i%500),
			ClientIP:   "192.0.2.1",
			ClientName: fmt.Sprintf("device-%03d", i%500),
		}
	}
	require.NoError(b, BatchInsertQueryLogs(entries))
	for _, tc := range []struct {
		name, search, client string
	}{
		{"domain", "host-499", ""},
		{"client", "", "device-499"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				page, err := GetQueryLogsPage(b.Context(), "", 10, tc.search, "", tc.client, "")
				require.NoError(b, err)
				require.Len(b, page.Entries, 10)
			}
		})
	}
}
