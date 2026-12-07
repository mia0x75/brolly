package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdministrativeReadsLeaveWriterCapacity(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "capacity.db")))
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{Domain: "blocked.example"}}))
	db, err := getDB()
	require.NoError(t, err)
	var active atomic.Int32
	release := make(chan struct{})
	held := make([]*sql.Conn, 0, writeConnections)
	for range writeConnections {
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		held = append(held, conn)
		require.NoError(t, conn.Raw(func(raw any) error {
			return raw.(*sqlite3.SQLiteConn).RegisterFunc("like", func(pattern, value, _escape string) bool {
				active.Add(1)
				<-release

				return strings.Contains(value, strings.Trim(pattern, "%"))
			}, false)
		}))
	}
	for _, conn := range held {
		require.NoError(t, conn.Close())
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, writeConnections)
	for range writeConnections {
		go func() {
			_, err := GetQueryLogsPage(ctx, "", 1, "blocked", "", "", "")
			done <- err
		}()
	}
	ready := assert.Eventually(t, func() bool { return active.Load() >= writeConnections-2 }, time.Second, time.Millisecond)
	writerCtx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	windowRollupsCurrent(writerCtx, time.Now(), true)
	batch, writeErr := NewBatchContext(writerCtx)
	if writeErr == nil {
		writeErr = BatchInsertQueryLogsContext(writerCtx, []*QueryLogEntry{{Domain: "writer.example"}}, batch)
		if writeErr == nil {
			writeErr = CommitBatch(batch)
		}
		RollbackBatch(batch)
	}
	blocked := active.Load()
	cancel()
	close(release)
	for range writeConnections {
		if err := <-done; err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
	}
	require.True(t, ready)
	require.NoError(t, writeErr, "administrative readers must leave capacity for the writer")
	require.LessOrEqual(t, blocked, int32(writeConnections-2))
}

func TestAdministrativeReadsCancelAtAdmission(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "admission.db")))
	for range readConnections {
		_, release, err := getReadDB(t.Context())
		require.NoError(t, err)
		defer release()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	for _, read := range []func() error{
		func() error {
			_, err := GetQueryLogsPage(ctx, "", 10, "", "", "", "")

			return err
		},
		func() error {
			_, err := GetMetricSeriesContext(ctx, DimensionGlobal, GranularityDay, "", 0, 1)

			return err
		},
		func() error {
			_, err := GetTopEntitiesContext(ctx, DimensionDomain, GranularityDay, 0, 1)

			return err
		},
		func() error {
			_, _, err := GetTopEntitiesWithTotals(ctx, DimensionDomain, MetricRange{}, MetricRange{})

			return err
		},
		func() error {
			_, err := GetEntitySuggestions(ctx, DimensionDomain, MetricRange{}, "", 10)

			return err
		},
	} {
		require.ErrorIs(t, read(), context.DeadlineExceeded)
	}
}
