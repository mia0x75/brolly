package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func TestCleanupYieldsToWriterBetweenRawBatches(t *testing.T) {
	for _, cancelCleanup := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "cancel"}[cancelCleanup], func(t *testing.T) {
			resetStorageState()
			t.Cleanup(resetStorageState)
			require.NoError(t, InitDB(filepath.Join(t.TempDir(), "batches.db")))
			conn, err := getDB()
			require.NoError(t, err)
			conn.SetMaxOpenConns(1)
			now := time.Now()
			const expiredCount = 1025
			entries := make([]*QueryLogEntry, expiredCount)
			for i := range entries {
				entries[i] = &QueryLogEntry{Timestamp: now.AddDate(0, -2, 0).UnixMilli(), Domain: "expired.test"}
			}
			require.NoError(t, BatchInsertQueryLogs(entries))
			require.NoError(t, MaintainWindowRollups(now))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			paused, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			registerCleanupFunction(t, conn, func() int {
				once.Do(func() {
					close(paused)
					<-resume
				})

				return 0
			})
			_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER pause_cleanup BEFORE DELETE ON query_logs
BEGIN SELECT cleanup_test_hook(); END`)
			require.NoError(t, err)
			type outcome struct {
				result CleanupResult
				err    error
			}
			finished := make(chan outcome, 1)
			go func() {
				result, err := CleanUpContext(ctx, 1)
				finished <- outcome{result: result, err: err}
			}()
			select {
			case <-paused:
			case <-time.After(5 * time.Second):
				t.Fatal("cleanup did not reach the first delete")
			}
			writerFinished := make(chan error, 1)
			remainingAtWrite := make(chan int, 1)
			writerStarted := make(chan struct{})
			writerCtx := cleanupWriterContext{entered: writerStarted}
			go func() {
				writerFinished <- WithWindowRollupUpdateContext(&writerCtx, func() error {
					return withTxContext(t.Context(), func(tx *sql.Tx) error {
						var remaining int
						if err := tx.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM query_logs WHERE domain_id = (SELECT id FROM entities WHERE value = ?)", "expired.test").Scan(&remaining); err != nil {
							return err
						}
						remainingAtWrite <- remaining
						err := BatchInsertQueryLogs([]*QueryLogEntry{{Timestamp: now.AddDate(0, -3, 0).UnixMilli(), Domain: "new-backdated.test"}}, Batch{tx: tx})
						if cancelCleanup {
							cancel()
						}

						return err
					})
				})
			}()
			select {
			case <-writerStarted:
			case <-time.After(5 * time.Second):
				close(resume)
				t.Fatal("writer never attempted the window lock")
			}
			close(resume)
			require.NoError(t, <-writerFinished)
			remaining := <-remainingAtWrite
			require.Positive(t, remaining, "writer was blocked until the entire history was deleted")
			got := <-finished
			if cancelCleanup {
				require.ErrorIs(t, got.err, context.Canceled)
				require.Equal(t, expiredCount-remaining, got.result.QueryLogsDeleted)
			} else {
				require.NoError(t, got.err)
				require.Equal(t, expiredCount, got.result.QueryLogsDeleted)
			}
			page, err := GetQueryLogsPage(t.Context(), "", 10, "new-backdated.test", "", "", "")
			require.NoError(t, err)
			require.Len(t, page.Entries, 1, "cleanup deleted a row inserted after its snapshot")
		})
	}
}

type cleanupWriterContext struct {
	entered chan struct{}
	once    sync.Once
}

func (c *cleanupWriterContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *cleanupWriterContext) Err() error                  { return nil }
func (c *cleanupWriterContext) Value(any) any               { return nil }

func (c *cleanupWriterContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })

	return nil
}

func TestCleanupCancellationReportsCommittedMetricBatches(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "metric-batches.db")))
	conn, err := getDB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	now := time.Now()
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	const expiredCount = 1025
	inputs := make([]MetricInput, expiredCount)
	for i := range inputs {
		inputs[i] = MetricInput{
			Dimension: DimensionDomain, Granularity: GranularityMinute,
			BucketStart: now.AddDate(0, -2, 0).Unix() + int64(i), Entity: "expired.test",
			Delta: MetricsDelta{Total: 1},
		}
	}
	require.NoError(t, UpsertMetrics(batch, inputs))
	require.NoError(t, CommitBatch(batch))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	registerCleanupFunction(t, conn, func() int {
		calls++
		if calls == 1025 {
			cancel()
		}

		return 0
	})
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER cancel_metric_cleanup BEFORE DELETE ON metrics
WHEN OLD.kind_id IN (SELECT id FROM kinds WHERE granularity='minute') BEGIN SELECT cleanup_test_hook(); END`)
	require.NoError(t, err)

	result, err := CleanUpContext(ctx, 1)
	require.ErrorIs(t, err, context.Canceled)
	var remaining int
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM metrics WHERE kind_id IN (SELECT id FROM kinds WHERE granularity = 'minute')`).Scan(&remaining))
	require.Positive(t, result.MetricsDeleted)
	require.Positive(t, remaining)
	require.Equal(t, expiredCount-remaining, result.MetricsDeleted)
}

func TestCleanupYieldsToWriterBetweenMetricBatches(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "metric-writer.db")))
	conn, err := getDB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	now := time.Now()
	const expiredCount = 1025
	inputs := make([]MetricInput, expiredCount)
	for i := range inputs {
		inputs[i] = MetricInput{
			Dimension: DimensionDomain, Granularity: GranularityMinute,
			BucketStart: now.AddDate(0, -2, 0).Unix() + int64(i), Entity: "expired.test",
			Delta: MetricsDelta{Total: 1},
		}
	}
	batch, err := NewBatch()
	require.NoError(t, err)
	require.NoError(t, UpsertMetrics(batch, inputs))
	require.NoError(t, CommitBatch(batch))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	registerCleanupFunction(t, conn, func() int {
		once.Do(func() {
			close(paused)
			<-resume
		})

		return 0
	})
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER pause_metric_cleanup BEFORE DELETE ON metrics
WHEN OLD.kind_id IN (SELECT id FROM kinds WHERE granularity='minute') BEGIN SELECT cleanup_test_hook(); END`)
	require.NoError(t, err)
	type outcome struct {
		result CleanupResult
		err    error
	}
	finished := make(chan outcome, 1)
	go func() {
		result, err := CleanUpContext(ctx, 1)
		finished <- outcome{result: result, err: err}
	}()
	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not reach metric deletion")
	}
	writerStarted := make(chan struct{})
	writerCtx := cleanupWriterContext{entered: writerStarted}
	writerFinished := make(chan error, 1)
	remainingAtWrite := make(chan int, 1)
	go func() {
		writerFinished <- WithWindowRollupUpdateContext(&writerCtx, func() error {
			return withTxContext(t.Context(), func(tx *sql.Tx) error {
				var remaining int
				if err := tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM metrics WHERE kind_id IN (SELECT id FROM kinds WHERE granularity = 'minute')`).Scan(&remaining); err != nil {
					return err
				}
				remainingAtWrite <- remaining
				err := BatchInsertQueryLogs([]*QueryLogEntry{{Timestamp: now.UnixMilli(), Domain: "writer.test"}}, Batch{tx: tx})
				cancel()

				return err
			})
		})
	}()
	select {
	case <-writerStarted:
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("writer never attempted the window lock")
	}
	close(resume)
	require.NoError(t, <-writerFinished)
	remaining := <-remainingAtWrite
	require.Positive(t, remaining, "writer was blocked until every metric was deleted")
	got := <-finished
	require.ErrorIs(t, got.err, context.Canceled)
	require.Equal(t, expiredCount-remaining, got.result.MetricsDeleted)
	page, err := GetQueryLogsPage(t.Context(), "", 10, "writer.test", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 1)
}

func registerCleanupFunction(t *testing.T, db *sql.DB, callback func() int) {
	t.Helper()
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(driverConn any) error {
		return driverConn.(*sqlite3.SQLiteConn).RegisterFunc("cleanup_test_hook", callback, false)
	}))
	require.NoError(t, conn.Close())
}
