package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
)

// Trailing window rollup definitions.
const (
	window7dDays  = 7
	window30dDays = 30

	// dimensionMeta holds internal bookkeeping rows (the rollup watermarks).
	// It is not a business dimension and is never ranked.
	dimensionMeta          = "meta"
	granularityWindowState = "window_state"
	// Legacy watermarks have no completeness certificate and must be rebuilt once.
	windowStateComplete = 1

	// rollupRetentionMarginDays is how many extra days of day buckets the
	// retention cleanup keeps beyond the 30-day window, so the rollup always
	// has the bucket it needs when a day leaves the window.
	rollupRetentionMarginDays = 2
)

// WindowSpec describes one trailing window rollup.
type WindowSpec struct {
	Granularity string
	Days        int
}

// WindowSpecs returns the trailing window rollups that are maintained for the
// dashboard Top lists.
func WindowSpecs() []WindowSpec {
	return []WindowSpec{
		{Granularity: GranularityWindow7d, Days: window7dDays},
		{Granularity: GranularityWindow30d, Days: window30dDays},
	}
}

// WindowStart returns the first day bucket of the trailing window ending at
// now. A window of n days includes today and the n-1 days before it.
func WindowStart(now time.Time, days int) int64 {
	// Keep a skipped local clock time from changing the selected calendar date.
	y, m, d := now.Date()

	return time.Date(y, m, d-(days-1), 0, 0, 0, 0, now.Location()).Unix()
}

// InWindow reports whether ts falls into the trailing window ending at now.
func InWindow(ts, now time.Time, days int) bool {
	day := DayBucket(ts)

	return day >= WindowStart(now, days) && day <= DayBucket(now)
}

//nolint:gochecknoglobals // process-wide readiness flag for the rollup tables
var windowRollupsReady = struct {
	atomic.Bool

	mu *semaphore.Weighted
}{mu: semaphore.NewWeighted(1)}

// WithWindowRollupUpdate keeps aggregation and its commit exclusive with maintenance.
func WithWindowRollupUpdate(update func() error) error {
	return WithWindowRollupUpdateContext(context.Background(), update)
}

// WithWindowRollupUpdateContext bounds waiting for maintenance by the caller's deadline.
func WithWindowRollupUpdateContext(ctx context.Context, update func() error) error {
	if err := windowRollupsReady.mu.Acquire(ctx, 1); err != nil {
		return err
	}
	defer windowRollupsReady.mu.Release(1)

	return update()
}

// WithCurrentWindowRollupsContext advances windows and keeps the update on the same clock snapshot.
func WithCurrentWindowRollupsContext(ctx context.Context, update func(time.Time) error) error {
	return WithWindowRollupUpdateContext(ctx, func() error {
		now := time.Now()
		if !WindowRollupsReady() || !windowRollupsCurrent(ctx, now, true) {
			if err := maintainWindowRollups(ctx, now); err != nil && ctx.Err() != nil {
				return err
			}
		}

		// Failed maintenance leaves rollups unavailable; the update still commits the source day buckets.
		return update(now)
	})
}

// WindowRollupsReady reports whether the window rollups cover the current
// window. Until the first successful maintenance run the dashboard falls back
// to the day buckets.
func WindowRollupsReady() bool {
	return windowRollupsReady.Load()
}

// WindowRollupsCurrent reports whether the stored rollup watermarks already
// cover the windows ending at now. A rollup left over from a previous day is
// stale: it still holds the day that just left the window, while the dashboard
// denominators already use the new window.
func WindowRollupsCurrent(now time.Time) bool {
	return windowRollupsCurrent(context.Background(), now, false)
}

func windowRollupsCurrent(ctx context.Context, now time.Time, requireComplete bool) bool {
	conn, err := getDB()
	if err != nil {
		return false
	}

	for _, spec := range WindowSpecs() {
		state, found, err := readWindowStateContext(ctx, conn, spec.Granularity)
		if err != nil || !found || state.start != WindowStart(now, spec.Days) ||
			(requireComplete && state.complete != windowStateComplete) {
			return false
		}
	}

	return true
}

// rebuildRollupSQL folds the day buckets of the current window into one row per
// domain and client. bucket_start is 0 for every rollup row.
const rebuildRollupSQL = `
WITH target(granularity,updated_at,start,end) AS (VALUES(?,?,?,?)), day AS (
  SELECT k.dimension,m.entity_id,MAX(l.value) AS label,
         SUM(total) AS total,SUM(blocked) AS blocked,SUM(cached) AS cached,SUM(forwarded) AS forwarded,
         SUM(filtered) AS filtered,SUM(local) AS local,SUM(other) AS other,SUM(dropped) AS dropped,
         SUM(errors) AS errors,SUM(total_latency_ms) AS total_latency_ms
  FROM metrics m JOIN kinds k ON k.id=m.kind_id JOIN entities l ON l.id=m.entity_label_id
  WHERE k.granularity='day' AND k.dimension IN ('domain','client')
    AND bucket_start >= (SELECT start FROM target) AND bucket_start <= (SELECT end FROM target)
  GROUP BY k.dimension,m.entity_id
)
INSERT INTO metrics (kind_id, bucket_start, entity_id, entity_label_id,
                     total, blocked, cached, forwarded, filtered, local, other,
                     dropped, errors, total_latency_ms, updated_at)
SELECT k.id,0,d.entity_id,l.id,d.total,d.blocked,d.cached,d.forwarded,d.filtered,
       d.local,d.other,d.dropped,d.errors,d.total_latency_ms,(SELECT updated_at FROM target)
FROM day d JOIN kinds k ON k.granularity=(SELECT granularity FROM target) AND k.dimension=d.dimension
JOIN entities l ON l.value=d.label`

// Timestamp ranges avoid advancing through local midnights that may not exist during DST changes.
const subtractRollupSQL = `
UPDATE metrics AS w
SET total            = MAX(w.total - d.total, 0),
    blocked          = MAX(w.blocked - d.blocked, 0),
    cached           = MAX(w.cached - d.cached, 0),
    forwarded        = MAX(w.forwarded - d.forwarded, 0),
    filtered         = MAX(w.filtered - d.filtered, 0),
    local            = MAX(w.local - d.local, 0),
    other            = MAX(w.other - d.other, 0),
    dropped          = MAX(w.dropped - d.dropped, 0),
    errors           = MAX(w.errors - d.errors, 0),
    total_latency_ms = MAX(w.total_latency_ms - d.total_latency_ms, 0),
    updated_at       = ?
FROM (
	SELECT entity_id,
	       SUM(total) AS total, SUM(blocked) AS blocked, SUM(cached) AS cached,
	       SUM(forwarded) AS forwarded, SUM(filtered) AS filtered, SUM(local) AS local,
	       SUM(other) AS other, SUM(dropped) AS dropped, SUM(errors) AS errors,
	       SUM(total_latency_ms) AS total_latency_ms
	FROM metrics
	WHERE kind_id = (SELECT id FROM kinds WHERE granularity = 'day' AND dimension = ?)
	  AND bucket_start >= ? AND bucket_start < ? AND entity_id <> 0
	GROUP BY entity_id
) AS d
WHERE w.kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND w.bucket_start = 0 AND w.entity_id = d.entity_id`

// deleteZeroRollupSQL drops rollup rows that no longer carry any counter, so
// entities that left the window do not linger.
const deleteZeroRollupSQL = `
DELETE FROM metrics
WHERE kind_id IN (SELECT id FROM kinds WHERE granularity = ?)
  AND total = 0 AND blocked = 0 AND cached = 0 AND forwarded = 0 AND filtered = 0
  AND local = 0 AND other = 0 AND dropped = 0 AND errors = 0 AND total_latency_ms = 0`

// MaintainWindowRollups keeps the trailing window rollups in sync with the day
// buckets. Each rollup row is one entity and holds the totals of the whole
// window; the dashboard Top lists read these rows instead of every day bucket.
//
// The rollups are maintained incrementally: the writer adds each query to the
// rollup of both windows, and this function subtracts the days that fall out of
// the window. On the first run (fresh database, or an upgrade from a schema
// without rollups) the rollup is rebuilt from the day buckets once.
//
// It is idempotent and cheap when no day boundary has been crossed.
func MaintainWindowRollups(now time.Time) error {
	return MaintainWindowRollupsContext(context.Background(), now)
}

// MaintainWindowRollupsContext propagates cancellation through every maintenance statement.
func MaintainWindowRollupsContext(ctx context.Context, now time.Time) error {
	return WithWindowRollupUpdateContext(ctx, func() error {
		return maintainWindowRollups(ctx, now)
	})
}

// The caller holds the rollup lock through maintenance and any dependent writes.
func maintainWindowRollups(ctx context.Context, now time.Time) error {
	windowRollupsReady.Store(false)
	var plan *rollupPlan
	err := withTxContext(ctx, func(tx *sql.Tx) error {
		var err error
		plan, err = planWindowRollups(ctx, tx, now)
		if err != nil {
			return err
		}
		if !plan.changed {
			return nil
		}
		// Commit invalidation first so interrupted maintenance is rebuilt after a restart.
		_, err = tx.ExecContext(ctx, `UPDATE metrics SET other = 0
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)`,
			granularityWindowState, dimensionMeta)
		if err != nil {
			return fmt.Errorf("can't invalidate window rollups: %w", err)
		}

		return nil
	})
	if err == nil && plan.changed {
		err = withTxContext(ctx, func(tx *sql.Tx) error {
			if err := plan.apply(ctx, tx, now); err != nil {
				return err
			}
			for _, spec := range plan.specs {
				if err := deleteZeroRollupRows(ctx, tx, spec.Granularity); err != nil {
					return err
				}
			}

			return nil
		})
	}
	windowRollupsReady.Store(err == nil)

	return err
}

// rollupPlan describes what each window needs: the day it should start at, the
// day it currently covers and whether it must be rebuilt from the day buckets.
type rollupPlan struct {
	changed bool
	specs   []WindowSpec
	starts  []int64
	storeds []int64
	rebuild []bool
	ends    []int64
}

// planWindowRollups reads the stored watermarks and computes the desired state
// of every window.
func planWindowRollups(ctx context.Context, tx *sql.Tx, now time.Time) (*rollupPlan, error) {
	specs := WindowSpecs()

	plan := &rollupPlan{
		specs:   specs,
		starts:  make([]int64, len(specs)),
		storeds: make([]int64, len(specs)),
		rebuild: make([]bool, len(specs)),
		ends:    make([]int64, len(specs)),
	}

	for i, spec := range specs {
		start := WindowStart(now, spec.Days)

		state, found, err := readWindowStateContext(ctx, tx, spec.Granularity)
		if err != nil {
			return nil, err
		}

		plan.starts[i] = start
		plan.storeds[i] = state.start
		// No watermark yet (first run or an upgrade), a zeroed watermark or
		// one ahead of the window (clock moved back) all need a rebuild.
		plan.rebuild[i] = !found || state.complete != windowStateComplete || state.start <= 0 || state.start > start ||
			(state.end < state.latest && DayBucket(now) > state.end)
		plan.ends[i] = state.latest
		plan.changed = plan.changed || plan.rebuild[i] || state.start != start || state.end != DayBucket(now)
	}

	return plan, nil
}

// apply rebuilds or trims each window and persists the new watermarks.
func (p *rollupPlan) apply(ctx context.Context, tx *sql.Tx, now time.Time) error {
	for i, spec := range p.specs {
		if p.rebuild[i] {
			if err := rebuildWindowRollup(ctx, tx, spec, p.starts[i], DayBucket(now)); err != nil {
				return err
			}
		} else if p.storeds[i] < p.starts[i] {
			if err := subtractRangeFromRollup(ctx, tx, spec, p.storeds[i], p.starts[i]); err != nil {
				return err
			}
		}
		// Keep the furthest covered day so a rollback cannot permanently exclude its data.
		if _, err := tx.ExecContext(ctx, `UPDATE metrics SET blocked = ?, cached = ?, other = 1
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND entity_id = (SELECT id FROM entities WHERE value = ?)`, DayBucket(now), max(DayBucket(now), p.ends[i]),
			granularityWindowState, dimensionMeta, spec.Granularity); err != nil {
			return fmt.Errorf("can't store %s coverage: %w", spec.Granularity, err)
		}
	}

	return nil
}

// windowStateID is the metric identifier of one rollup watermark row.
func windowStateID(granularity string) string {
	return metricID(dimensionMeta, granularityWindowState, 0, granularity)
}

// rowQuerier is the read side shared by *sql.DB and *sql.Tx.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type windowState struct {
	start    int64
	end      int64
	latest   int64
	complete int // Reuse the meta row's other counter to avoid a schema migration.
}

func readWindowStateContext(ctx context.Context, q rowQuerier, granularity string) (windowState, bool, error) {
	var state windowState

	err := q.QueryRowContext(ctx, `
SELECT total, blocked, cached, other FROM metrics
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND bucket_start = 0 AND entity_id = (SELECT id FROM entities WHERE value = ?)`,
		granularityWindowState, dimensionMeta, granularity).Scan(&state.start, &state.end, &state.latest, &state.complete)
	if errors.Is(err, sql.ErrNoRows) {
		return state, false, nil
	}

	if err != nil {
		return state, false, fmt.Errorf("can't read %s watermark: %w", granularity, err)
	}

	return state, true, nil
}

func invalidateIncompleteWindowRollups(ctx context.Context, tx *sql.Tx, inputs map[string]*MetricInput) error {
	for _, spec := range WindowSpecs() {
		state, found, err := readWindowStateContext(ctx, tx, spec.Granularity)
		if err != nil {
			return err
		}
		if !found || state.complete != windowStateComplete {
			continue
		}
		complete, latest := windowDeltasMatch(inputs, spec.Granularity, state)
		if complete {
			continue
		}
		// Source buckets and their invalidation must commit or roll back together.
		if _, err := tx.ExecContext(ctx, `UPDATE metrics SET other = 0, cached = ?
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND bucket_start = 0 AND entity_id = (SELECT id FROM entities WHERE value = ?)`,
			latest, granularityWindowState, dimensionMeta, spec.Granularity); err != nil {
			return fmt.Errorf("can't invalidate %s coverage: %w", spec.Granularity, err)
		}
	}

	return nil
}

func windowDeltasMatch(inputs map[string]*MetricInput, granularity string, state windowState) (bool, int64) {
	type entityKey struct{ dimension, entity string }
	windowCount := 0
	for _, input := range inputs {
		if input.Granularity == granularity {
			windowCount++
		}
	}
	// Reuse the input strings and reserve the window's entity count to avoid key formatting and map growth.
	expected := make(map[entityKey]MetricsDelta, windowCount)
	latest := state.latest
	for _, input := range inputs {
		if input.Granularity != GranularityDay ||
			(input.Dimension != DimensionDomain && input.Dimension != DimensionClient) || input.Delta == (MetricsDelta{}) {
			continue
		}
		latest = max(latest, input.BucketStart)
		if input.BucketStart < state.start || input.BucketStart > state.end {
			continue
		}
		key := entityKey{input.Dimension, input.Entity}
		delta := expected[key]
		delta.Add(input.Delta)
		expected[key] = delta
	}
	for _, input := range inputs {
		if input.Granularity != granularity {
			continue
		}
		if input.BucketStart != 0 {
			if input.Delta != (MetricsDelta{}) {
				return false, latest
			}

			continue
		}
		key := entityKey{input.Dimension, input.Entity}
		if input.Delta != expected[key] {
			return false, latest
		}
		delete(expected, key)
	}

	return len(expected) == 0 && latest <= state.latest, latest
}

// writeWindowStart persists the rollup watermark.
func writeWindowStart(granularity string, start int64) error {
	return withTx(func(tx *sql.Tx) error {
		return writeWindowStartTx(context.Background(), tx, granularity, start)
	})
}

// writeWindowStartTx persists the rollup watermark inside tx.
func writeWindowStartTx(ctx context.Context, tx *sql.Tx, granularity string, start int64) error {
	if start < 0 {
		return fmt.Errorf("negative window start: %d", start)
	}

	return putMetricRowContext(ctx, tx, &MetricRow{
		ID:          windowStateID(granularity),
		Dimension:   dimensionMeta,
		Granularity: granularityWindowState,
		Entity:      granularity,
		Total:       uint64(start),
		UpdatedAt:   updatedAt(),
	})
}

// rebuildWindowRollup recomputes the rollup of one window from the day buckets
// and replaces the stored rows. It is used on the first run and after the
// watermark was lost.
func rebuildWindowRollup(ctx context.Context, tx *sql.Tx, spec WindowSpec, start, end int64) error {
	_, err := tx.ExecContext(ctx,
		`DELETE FROM metrics WHERE kind_id IN (SELECT id FROM kinds WHERE granularity = ?)`, spec.Granularity)
	if err != nil {
		return fmt.Errorf("can't clear %s metrics: %w", spec.Granularity, err)
	}

	refs := newReferences()
	if err := refs.resolveMetrics(ctx, tx, []MetricInput{
		{Granularity: spec.Granularity, Dimension: DimensionDomain},
		{Granularity: spec.Granularity, Dimension: DimensionClient},
	}); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, rebuildRollupSQL,
		spec.Granularity, updatedAt(), start, end)
	if err != nil {
		return fmt.Errorf("can't rebuild %s metrics: %w", spec.Granularity, err)
	}

	return writeWindowStartTx(ctx, tx, spec.Granularity, start)
}

func subtractRangeFromRollup(ctx context.Context, tx *sql.Tx, spec WindowSpec, start, end int64) error {
	for _, dimension := range []string{DimensionDomain, DimensionClient} {
		_, err := tx.ExecContext(ctx, subtractRollupSQL,
			updatedAt(), dimension, start, end, spec.Granularity, dimension)
		if err != nil {
			return fmt.Errorf("can't expire %s range [%d, %d) from %s: %w",
				dimension, start, end, spec.Granularity, err)
		}
	}

	return writeWindowStartTx(ctx, tx, spec.Granularity, end)
}

// deleteZeroRollupRows drops the rollup rows that no longer carry a counter.
func deleteZeroRollupRows(ctx context.Context, tx *sql.Tx, granularity string) error {
	if _, err := tx.ExecContext(ctx, deleteZeroRollupSQL, granularity); err != nil {
		return fmt.Errorf("can't prune %s metrics: %w", granularity, err)
	}

	return nil
}
