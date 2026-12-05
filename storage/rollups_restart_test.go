package storage

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWindowRollupsReuseCompleteStateAfterRestart(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(map[bool]string{false: "clean", true: "rolled_back_source_write"}[rollback], func(t *testing.T) {
			resetStorageState()
			t.Cleanup(resetStorageState)
			path := filepath.Join(t.TempDir(), "restart.db")
			require.NoError(t, InitDB(path))
			now := time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC)
			writeRollupSource(t, now, 3, true)
			require.NoError(t, MaintainWindowRollups(now))
			if rollback {
				writeRollupSource(t, now, 9, false)
			}
			conn, err := getDB()
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER reject_rebuild BEFORE DELETE ON metrics
WHEN OLD.kind_id IN (SELECT id FROM kinds WHERE granularity IN ('window_7d','window_30d'))
BEGIN SELECT RAISE(ABORT, 'unexpected full rebuild'); END`)
			require.NoError(t, err)
			require.NoError(t, CloseDB())
			require.NoError(t, InitDB(path))

			require.NoError(t, MaintainWindowRollups(now))
			require.True(t, WindowRollupsReady())
			rows, err := GetTopEntities(DimensionDomain, GranularityWindow30d, 0, 0)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, uint64(3), rows[0].Total)
		})
	}
}

func TestWindowRollupsRebuildAfterSourceOnlyCommit(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same_process", true: "restart"}[restart], func(t *testing.T) {
			resetStorageState()
			t.Cleanup(resetStorageState)
			path := filepath.Join(t.TempDir(), "dirty.db")
			require.NoError(t, InitDB(path))
			now := time.Now()
			writeRollupSource(t, now, 3, true)
			require.NoError(t, MaintainWindowRollups(now))
			writeRollupSource(t, now, 2, true)
			if restart {
				require.NoError(t, CloseDB())
				require.NoError(t, InitDB(path))
			}
			require.NoError(t, WithCurrentWindowRollupsContext(t.Context(), func(time.Time) error {
				rows, err := GetTopEntities(DimensionDomain, GranularityWindow30d, 0, 0)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, uint64(5), rows[0].Total, "writer reused a window with a missing delta")

				return nil
			}))
			require.NoError(t, CloseDB())
			require.NoError(t, InitDB(path))
			require.NoError(t, MaintainWindowRollups(now))
			for _, spec := range WindowSpecs() {
				rows, err := GetTopEntities(DimensionDomain, spec.Granularity, 0, 0)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, uint64(5), rows[0].Total)
			}
		})
	}
}

func TestWindowRollupsPersistMaintenanceFailureAcrossRestart(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "failed-maintenance.db")
	require.NoError(t, InitDB(path))
	now := time.Now()
	writeRollupSource(t, now, 3, true)
	require.NoError(t, MaintainWindowRollups(now))
	conn, err := getDB()
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER fail_expiry BEFORE UPDATE ON metrics
WHEN OLD.kind_id IN (SELECT id FROM kinds WHERE granularity='window_7d') BEGIN SELECT RAISE(ABORT, 'expiry unavailable'); END`)
	require.NoError(t, err)
	// An expiring source row makes the failing UPDATE observable.
	writeRollupSource(t, now.AddDate(0, 0, -6), 2, true)
	require.NoError(t, MaintainWindowRollups(now))
	require.ErrorContains(t, MaintainWindowRollups(now.AddDate(0, 0, 1)), "expiry unavailable")
	_, err = conn.ExecContext(t.Context(), `DROP TRIGGER fail_expiry`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER reject_rebuild BEFORE DELETE ON metrics
WHEN OLD.kind_id IN (SELECT id FROM kinds WHERE granularity IN ('window_7d','window_30d')) BEGIN SELECT RAISE(ABORT, 'rebuilding failed state'); END`)
	require.NoError(t, err)
	require.NoError(t, CloseDB())
	require.NoError(t, InitDB(path))
	require.ErrorContains(t, MaintainWindowRollups(now), "rebuilding failed state")
}

func TestWindowRollupDirtyMarkerRollsBackWithSourceWrites(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "atomic-marker.db")))
	now := time.Now()
	writeRollupSource(t, now, 3, true)
	require.NoError(t, MaintainWindowRollups(now))
	conn, err := getDB()
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TRIGGER reject_dirty_marker BEFORE UPDATE ON metrics
WHEN OLD.kind_id IN (SELECT id FROM kinds WHERE granularity='window_state') AND NEW.other = 0 BEGIN SELECT RAISE(ABORT, 'marker unavailable'); END`)
	require.NoError(t, err)
	batch, err := NewBatch()
	require.NoError(t, err)
	require.NoError(t, BatchInsertQueryLogs([]*QueryLogEntry{{Timestamp: now.UnixMilli(), Domain: "rolled-back.test"}}, batch))
	err = UpsertMetrics(batch, []MetricInput{{
		Dimension: DimensionDomain, Granularity: GranularityDay, BucketStart: DayBucket(now),
		Entity: "restart.test", Delta: MetricsDelta{Total: 2},
	}})
	require.ErrorContains(t, err, "marker unavailable")
	RollbackBatch(batch)
	page, err := GetQueryLogsPage(t.Context(), "", 10, "", "", "", "")
	require.NoError(t, err)
	require.Empty(t, page.Entries)
	rows, err := GetMetricSeries(DimensionDomain, GranularityDay, "restart.test", DayBucket(now), DayBucket(now))
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, uint64(3), rows[0].Total)
}

func TestWindowRollupsDetectIncompleteCounterDeltas(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "partial-deltas.db")
	require.NoError(t, InitDB(path))
	now := time.Now()
	writeRollupSource(t, now, 3, true)
	require.NoError(t, MaintainWindowRollups(now))
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	inputs := make([]MetricInput, 0, 3)
	inputs = append(inputs, MetricInput{
		Dimension: DimensionDomain, Granularity: GranularityDay, BucketStart: DayBucket(now),
		Entity: "restart.test", Delta: MetricsDelta{Total: 2, Blocked: 1},
	})
	for _, spec := range WindowSpecs() {
		inputs = append(inputs, MetricInput{
			Dimension: DimensionDomain, Granularity: spec.Granularity,
			Entity: "restart.test", Delta: MetricsDelta{Total: 2},
		})
	}
	require.NoError(t, UpsertMetrics(batch, inputs))
	require.NoError(t, CommitBatch(batch))
	require.NoError(t, MaintainWindowRollups(now))
	require.NoError(t, CloseDB())
	require.NoError(t, InitDB(path))
	require.NoError(t, MaintainWindowRollups(now))
	for _, spec := range WindowSpecs() {
		rows, err := GetTopEntities(DimensionDomain, spec.Granularity, 0, 0)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, uint64(5), rows[0].Total)
		require.Equal(t, uint64(1), rows[0].Blocked)
	}
}

func TestWindowRollupsRecoverFutureBucketsAcrossRestart(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	path := filepath.Join(t.TempDir(), "future-source.db")
	require.NoError(t, InitDB(path))
	now := time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC)
	writeRollupSource(t, now, 3, true)
	require.NoError(t, MaintainWindowRollups(now))
	writeRollupSource(t, now.AddDate(0, 0, 1), 2, true)
	require.NoError(t, MaintainWindowRollups(now))
	require.NoError(t, CloseDB())
	require.NoError(t, InitDB(path))
	require.NoError(t, MaintainWindowRollups(now))
	require.NoError(t, MaintainWindowRollups(now.AddDate(0, 0, 1)))
	for _, spec := range WindowSpecs() {
		rows, err := GetTopEntities(DimensionDomain, spec.Granularity, 0, 0)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, uint64(5), rows[0].Total)
	}
}

func writeRollupSource(t *testing.T, now time.Time, total uint64, commit bool) {
	t.Helper()
	batch, err := NewBatch()
	require.NoError(t, err)
	defer RollbackBatch(batch)
	require.NoError(t, UpsertMetrics(batch, []MetricInput{{
		Dimension: DimensionDomain, Granularity: GranularityDay, BucketStart: DayBucket(now),
		Entity: "restart.test", EntityLabel: "restart.test", Delta: MetricsDelta{Total: total},
	}}))
	if commit {
		require.NoError(t, CommitBatch(batch))
	}
}
