package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Metric dimensions.
const (
	DimensionGlobal    = "global"
	DimensionDomain    = "domain"
	DimensionClient    = "client"
	DimensionQueryType = "query_type"
)

// Metric granularities.
const (
	GranularityMinute  = "minute"
	GranularityHour    = "hour"
	GranularityDay     = "day"
	GranularityAllTime = "all_time"

	// GranularityWindow7d and GranularityWindow30d hold one row per entity
	// with the totals of the trailing window. The dashboard Top lists read
	// them instead of summing hundreds of thousands of day buckets.
	GranularityWindow7d  = "window_7d"
	GranularityWindow30d = "window_30d"
)

// Response categories used when an entry is folded into a metric bucket.
const (
	StatTotal     = "total"
	StatCached    = "cached"
	StatForwarded = "forwarded"
	StatBlocked   = "blocked"
	StatFiltered  = "filtered"
	StatLocal     = "local"
	StatError     = "error"
	StatOther     = "other"
	StatDropped   = "dropped"
)

// upsertMetricSQL adds a delta to an existing metric row or creates it. SQLite
// evaluates the whole statement inside the surrounding transaction, so the
// previous read-modify-write round trip disappears.
const upsertMetricSQL = `
INSERT INTO metrics (kind_id, bucket_start, entity_id, entity_label_id,
                     total, blocked, cached, forwarded, filtered, local, other,
                     dropped, errors, total_latency_ms, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (kind_id, bucket_start, entity_id) DO UPDATE SET
	total            = total + excluded.total,
	blocked          = blocked + excluded.blocked,
	cached           = cached + excluded.cached,
	forwarded        = forwarded + excluded.forwarded,
	filtered         = filtered + excluded.filtered,
	local            = local + excluded.local,
	other            = other + excluded.other,
	dropped          = dropped + excluded.dropped,
	errors           = errors + excluded.errors,
	total_latency_ms = total_latency_ms + excluded.total_latency_ms,
	entity_label_id  = CASE WHEN excluded.entity_label_id <> 0 THEN excluded.entity_label_id
	                        ELSE entity_label_id END,
	updated_at       = excluded.updated_at`

// putMetricSQL writes a row with absolute values. Rollup rebuilds and fixtures
// use it instead of the delta upsert.
const putMetricSQL = `
INSERT INTO metrics (kind_id, bucket_start, entity_id, entity_label_id,
                     total, blocked, cached, forwarded, filtered, local, other,
                     dropped, errors, total_latency_ms, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (kind_id, bucket_start, entity_id) DO UPDATE SET
	entity_label_id  = excluded.entity_label_id,
	total            = excluded.total,
	blocked          = excluded.blocked,
	cached           = excluded.cached,
	forwarded        = excluded.forwarded,
	filtered         = excluded.filtered,
	local            = excluded.local,
	other            = excluded.other,
	dropped          = excluded.dropped,
	errors           = excluded.errors,
	total_latency_ms = excluded.total_latency_ms,
	updated_at       = excluded.updated_at`

// MetricRow is a persisted metrics row.
type MetricRow struct {
	ID           string
	Dimension    string
	Granularity  string
	BucketStart  int64
	Entity       string
	EntityLabel  string
	Total        uint64
	Blocked      uint64
	Cached       uint64
	Forwarded    uint64
	Filtered     uint64
	Local        uint64
	Other        uint64
	Dropped      uint64
	Errors       uint64
	TotalLatency uint64
	UpdatedAt    int64
}

// MetricsDelta is a set of counter increments for one metric bucket. Total is
// incremented once per query (including dropped and failed queries); errors and
// dropped are also exposed as dedicated counters.
// TotalLatencyMs only includes queries counted by Total - Dropped - Errors.
type MetricsDelta struct {
	Total          uint64
	Blocked        uint64
	Cached         uint64
	Forwarded      uint64
	Filtered       uint64
	Local          uint64
	Other          uint64
	Dropped        uint64
	Errors         uint64
	TotalLatencyMs uint64
}

// Add merges other into d.
func (d *MetricsDelta) Add(other MetricsDelta) {
	d.Total += other.Total
	d.Blocked += other.Blocked
	d.Cached += other.Cached
	d.Forwarded += other.Forwarded
	d.Filtered += other.Filtered
	d.Local += other.Local
	d.Other += other.Other
	d.Dropped += other.Dropped
	d.Errors += other.Errors
	d.TotalLatencyMs += other.TotalLatencyMs
}

// MetricInput is one metric bucket increment to stage into a batch.
type MetricInput struct {
	Dimension   string
	Granularity string
	BucketStart int64
	Entity      string
	EntityLabel string
	Delta       MetricsDelta
}

// EntityMetric is the aggregated result for one entity over a window.
type EntityMetric struct {
	Entity  string
	Label   string
	Total   uint64
	Blocked uint64
}

// GlobalStats is the counter set for one global bucket.
type GlobalStats struct {
	Total          uint64
	Blocked        uint64
	Cached         uint64
	Forwarded      uint64
	Filtered       uint64
	Local          uint64
	Other          uint64
	Dropped        uint64
	Errors         uint64
	TotalLatencyMs uint64
}

// CacheHitRate returns cached / (cached + forwarded), matching the legacy
// statistics collector formula.
func (s GlobalStats) CacheHitRate() float64 {
	lookups := s.Cached + s.Forwarded
	if lookups == 0 {
		return 0
	}

	return float64(s.Cached) / float64(lookups)
}

// AverageResponseMs returns the mean response time excluding dropped and errored
// queries, including DNSSEC validation failures. TotalLatencyMs must exclude them too.
func (s GlobalStats) AverageResponseMs() uint64 {
	answered := s.Total - min(s.Dropped+s.Errors, s.Total)
	if answered == 0 {
		return 0
	}

	return s.TotalLatencyMs / answered
}

// StatCategory maps a stored response type to its metric category.
func StatCategory(responseType string) string {
	switch responseType {
	case "CACHED":
		return StatCached
	case "RESOLVED", "CONDITIONAL":
		return StatForwarded
	case "BLOCKED", "REBIND":
		return StatBlocked
	case "FILTERED", "NOTFQDN":
		return StatFiltered
	case "CUSTOMDNS", "HOSTSFILE", "SPECIAL", "SYNTHESIZED":
		return StatLocal
	case "BOGUS":
		return StatError
	default:
		return StatOther
	}
}

// ClientEntity returns the stable client metric key and display label. Named
// clients are keyed by their resolved name; unnamed clients fall back to IP.
func ClientEntity(ip, name string) (entity, label string) {
	label = strings.TrimSpace(name)
	if label == "" {
		label = ip
	}

	return label, label
}

// DayBucket returns the Unix timestamp of the start of t's local day.
func DayBucket(t time.Time) int64 {
	y, m, d := t.Date()

	return time.Date(y, m, d, 0, 0, 0, 0, t.Location()).Unix()
}

// BucketStart returns the metric bucket start for granularity.
func BucketStart(t time.Time, granularity string) int64 {
	switch granularity {
	case GranularityMinute:
		return t.Truncate(time.Minute).Unix()
	case GranularityHour:
		return t.Truncate(time.Hour).Unix()
	case GranularityDay:
		return DayBucket(t)
	default:
		return 0
	}
}

// UpsertMetrics stages every metric increment into batch. Buckets are
// accumulated by the query log writer before this call, so each metrics row is
// touched at most once per flush.
//
// Inputs that address the same metric bucket are merged first, because a batch
// may only contain one delta per primary key.
func UpsertMetrics(batch Batch, inputs []MetricInput) error {
	return UpsertMetricsContext(context.Background(), batch, inputs)
}

// UpsertMetricsContext lets shutdown interrupt metric writes in the active batch.
func UpsertMetricsContext(ctx context.Context, batch Batch, inputs []MetricInput) error {
	if len(inputs) == 0 {
		return nil
	}

	if batch.tx == nil {
		return errors.New("can't upsert metrics without a transaction")
	}

	merged, order, err := mergeMetricInputs(inputs)
	if err != nil {
		return err
	}
	refs := batch.references()
	if err := refs.resolveMetrics(ctx, batch.tx, inputs); err != nil {
		return err
	}

	stmt, err := batch.tx.PrepareContext(ctx, upsertMetricSQL)
	if err != nil {
		return fmt.Errorf("can't prepare %s upsert: %w", TableMetrics, err)
	}

	defer stmt.Close()

	now := updatedAt()

	for _, id := range order {
		input := merged[id]

		_, err := stmt.ExecContext(
			ctx,
			refs.kinds[referenceKey{input.Granularity, input.Dimension}], input.BucketStart,
			refs.entities[referenceKey{first: input.Entity}], refs.entities[referenceKey{first: input.EntityLabel}],
			input.Delta.Total, input.Delta.Blocked, input.Delta.Cached, input.Delta.Forwarded,
			input.Delta.Filtered, input.Delta.Local, input.Delta.Other, input.Delta.Dropped,
			input.Delta.Errors, input.Delta.TotalLatencyMs, now,
		)
		if err != nil {
			return fmt.Errorf("can't upsert %s metric %s: %w", TableMetrics, id, err)
		}
	}

	return invalidateIncompleteWindowRollups(ctx, batch.tx, merged)
}

// mergeMetricInputs merges the inputs that address the same metric bucket and
// returns them in the order of their first occurrence.
func mergeMetricInputs(inputs []MetricInput) (map[string]*MetricInput, []string, error) {
	merged := make(map[string]*MetricInput, len(inputs))
	order := make([]string, 0, len(inputs))

	for _, input := range inputs {
		if input.Dimension == "" || input.Granularity == "" {
			return nil, nil, fmt.Errorf("invalid metric input: dimension=%q granularity=%q",
				input.Dimension, input.Granularity)
		}

		id := metricID(input.Dimension, input.Granularity, input.BucketStart, input.Entity)

		existing, ok := merged[id]
		if !ok {
			copied := input
			merged[id] = &copied
			order = append(order, id)

			continue
		}

		existing.Delta.Add(input.Delta)

		if input.EntityLabel != "" {
			existing.EntityLabel = input.EntityLabel
		}
	}

	return merged, order, nil
}

func putMetricRowContext(ctx context.Context, tx *sql.Tx, row *MetricRow) error {
	return putMetricRowsContext(ctx, tx, []*MetricRow{row})
}

func putMetricRowsContext(ctx context.Context, tx *sql.Tx, rows []*MetricRow) error {
	refs := newReferences()
	inputs := make([]MetricInput, 0, len(rows))
	for _, row := range rows {
		inputs = append(inputs, MetricInput{Granularity: row.Granularity, Dimension: row.Dimension,
			Entity: row.Entity, EntityLabel: row.EntityLabel})
	}
	if err := refs.resolveMetrics(ctx, tx, inputs); err != nil {
		return err
	}
	for _, row := range rows {
		_, err := tx.ExecContext(ctx, putMetricSQL,
			refs.kinds[referenceKey{row.Granularity, row.Dimension}], row.BucketStart,
			refs.entities[referenceKey{first: row.Entity}], refs.entities[referenceKey{first: row.EntityLabel}],
			row.Total, row.Blocked, row.Cached, row.Forwarded, row.Filtered, row.Local,
			row.Other, row.Dropped, row.Errors, row.TotalLatency, row.UpdatedAt,
		)
		if err != nil {
			return fmt.Errorf("can't write %s metric %s: %w", TableMetrics, row.ID, err)
		}
	}

	return nil
}

// metricID builds the stable identifier of a metric bucket.
func metricID(dimension, granularity string, bucketStart int64, entity string) string {
	return fmt.Sprintf("%s:%s:%d:%s", dimension, granularity, bucketStart, entity)
}

const metricSelect = `
SELECT k.granularity, k.dimension, m.bucket_start, e.value, l.value,
       m.total, m.blocked, m.cached, m.forwarded, m.filtered, m.local, m.other, m.dropped, m.errors,
       m.total_latency_ms, m.updated_at
FROM metrics m`

const metricJoins = ` JOIN kinds k ON k.id=m.kind_id
JOIN entities e ON e.id=m.entity_id JOIN entities l ON l.id=m.entity_label_id `

// scanMetricRows decodes every row of a metrics query.
func scanMetricRows(rows *sql.Rows) ([]*MetricRow, error) {
	defer rows.Close()

	result := make([]*MetricRow, 0)

	for rows.Next() {
		row, err := scanMetricRow(rows)
		if err != nil {
			return nil, err
		}

		result = append(result, row)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("can't read %s: %w", TableMetrics, err)
	}

	return result, nil
}

// metricScanner is implemented by *sql.Row and *sql.Rows.
type metricScanner interface {
	Scan(dest ...any) error
}

// scanMetricRow decodes one metrics row. SQLite stores integers as signed
// 64-bit values; the counters are converted back to uint64.
func scanMetricRow(scanner metricScanner) (*MetricRow, error) {
	var (
		row     MetricRow
		total   int64
		blocked int64
		cached  int64
		forward int64
		filter  int64
		local   int64
		other   int64
		dropped int64
		errs    int64
		latency int64
	)

	err := scanner.Scan(
		&row.Granularity, &row.Dimension, &row.BucketStart, &row.Entity, &row.EntityLabel,
		&total, &blocked, &cached, &forward, &filter, &local, &other, &dropped, &errs,
		&latency, &row.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}

	row.ID = metricID(row.Dimension, row.Granularity, row.BucketStart, row.Entity)
	row.Total = uint64(total)          //nolint:gosec // counters are non-negative
	row.Blocked = uint64(blocked)      //nolint:gosec // counters are non-negative
	row.Cached = uint64(cached)        //nolint:gosec // counters are non-negative
	row.Forwarded = uint64(forward)    //nolint:gosec // counters are non-negative
	row.Filtered = uint64(filter)      //nolint:gosec // counters are non-negative
	row.Local = uint64(local)          //nolint:gosec // counters are non-negative
	row.Other = uint64(other)          //nolint:gosec // counters are non-negative
	row.Dropped = uint64(dropped)      //nolint:gosec // counters are non-negative
	row.Errors = uint64(errs)          //nolint:gosec // counters are non-negative
	row.TotalLatency = uint64(latency) //nolint:gosec // counters are non-negative

	return &row, nil
}

// GetMetricSeries returns the stored rows of one dimension/granularity in the
// inclusive bucket range [start, end], ordered by bucket and entity. When
// entity is set only that entity is returned.
func GetMetricSeries(dimension, granularity, entity string, start, end int64) ([]*MetricRow, error) {
	return GetMetricSeriesContext(context.Background(), dimension, granularity, entity, start, end)
}

// GetMetricSeriesContext reads an inclusive series while observing cancellation.
func GetMetricSeriesContext(
	ctx context.Context, dimension, granularity, entity string, start, end int64,
) ([]*MetricRow, error) {
	if end < start {
		return nil, nil
	}

	conn, release, err := getReadDB(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	query, args := metricSeriesQuery(dimension, granularity, entity, start, end)
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("can't scan %s metrics: %w", TableMetrics, err)
	}

	result, err := scanMetricRows(rows)
	if err != nil {
		return nil, fmt.Errorf("can't scan %s metrics: %w", TableMetrics, err)
	}

	return result, nil
}

func metricSeriesQuery(dimension, granularity, entity string, start, end int64) (string, []any) {
	var (
		builder strings.Builder
		args    []any
	)

	builder.WriteString(metricSelect)
	if entity != "" {
		// Without ANALYZE, SQLite otherwise prefers scanning every entity in the bucket range.
		builder.WriteString(" INDEXED BY idx_metrics_entity")
	}
	builder.WriteString(metricJoins)
	builder.WriteString(`
WHERE m.kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND bucket_start >= ? AND bucket_start <= ?`)
	args = append(args, granularity, dimension, start, end)

	if entity != "" {
		builder.WriteString(" AND m.entity_id = (SELECT id FROM entities WHERE value = ?)")
		args = append(args, entity)
	}

	if entity == "" {
		builder.WriteString(" ORDER BY bucket_start, e.value")
	} else {
		builder.WriteString(" ORDER BY bucket_start")
	}

	return builder.String(), args
}

// GetGlobalStats returns the global counters for one bucket. A missing bucket
// returns zero values.
func GetGlobalStats(granularity string, bucketStart int64) (GlobalStats, error) {
	return GetGlobalStatsContext(context.Background(), granularity, bucketStart)
}

// GetGlobalStatsContext reads one global bucket while observing cancellation.
func GetGlobalStatsContext(
	ctx context.Context, granularity string, bucketStart int64,
) (GlobalStats, error) {
	rows, err := GetMetricSeriesContext(ctx, DimensionGlobal, granularity, "", bucketStart, bucketStart)
	if err != nil {
		return GlobalStats{}, err
	}

	if len(rows) == 0 {
		return GlobalStats{}, nil
	}

	row := rows[0]

	return GlobalStats{
		Total:          row.Total,
		Blocked:        row.Blocked,
		Cached:         row.Cached,
		Forwarded:      row.Forwarded,
		Filtered:       row.Filtered,
		Local:          row.Local,
		Other:          row.Other,
		Dropped:        row.Dropped,
		Errors:         row.Errors,
		TotalLatencyMs: row.TotalLatency,
	}, nil
}

// GetTopEntities aggregates rows for one dimension/granularity across every
// entity in the inclusive bucket range. It never prunes entities by rank: the
// caller receives the complete source set and decides how to rank copies.
func GetTopEntities(dimension, granularity string, start, end int64) ([]EntityMetric, error) {
	return GetTopEntitiesContext(context.Background(), dimension, granularity, start, end)
}

// GetTopEntitiesContext aggregates entities while observing cancellation.
func GetTopEntitiesContext(
	ctx context.Context, dimension, granularity string, start, end int64,
) ([]EntityMetric, error) {
	conn, release, err := getReadDB(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	rows, err := conn.QueryContext(ctx, `
SELECT e.value, MAX(l.value), SUM(total), SUM(blocked)
FROM metrics m JOIN entities e ON e.id=m.entity_id JOIN entities l ON l.id=m.entity_label_id
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND bucket_start >= ? AND bucket_start <= ?
  AND entity_id <> 0
GROUP BY entity_id
HAVING SUM(total) > 0 OR SUM(blocked) > 0
ORDER BY SUM(total) DESC, e.value ASC`,
		granularity, dimension, start, end)
	if err != nil {
		return nil, fmt.Errorf("can't aggregate %s metrics: %w", TableMetrics, err)
	}

	return scanEntityMetrics(rows)
}

// MetricRange selects inclusive fallback buckets; Rollup is used only with matching persisted coverage.
type MetricRange struct {
	Granularity string
	Rollup      string
	Start       int64
	End         int64
}

// Select the source inside the statement so maintenance cannot change it between reads.
const metricSourceCTE = `
WITH ready(ok) AS (
  SELECT EXISTS (
    SELECT 1 FROM metrics
    WHERE kind_id = (SELECT id FROM kinds WHERE granularity = 'window_state' AND dimension = 'meta')
      AND bucket_start = 0 AND entity_id = (SELECT id FROM entities WHERE value = ? AND value <> '')
      AND total = ? AND blocked = ? AND other = 1
  )
), source(granularity, start, end) AS (
  SELECT CASE WHEN ok THEN ? ELSE ? END,
         CASE WHEN ok THEN 0 ELSE ? END,
         CASE WHEN ok THEN 0 ELSE ? END
  FROM ready
)
`

const metricSourceWhere = `
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = (SELECT granularity FROM source) AND dimension = ?)
  AND bucket_start >= (SELECT start FROM source)
  AND bucket_start <= (SELECT end FROM source)`

func (r MetricRange) sourceArgs() []any {
	return []any{r.Rollup, r.Start, r.End, r.Rollup, r.Granularity, r.Start, r.End}
}

// GetTopEntitiesWithTotals reads entity counts and global totals from one SQLite statement snapshot.
func GetTopEntitiesWithTotals(
	ctx context.Context, dimension string, entities, totals MetricRange,
) ([]EntityMetric, GlobalStats, error) {
	conn, release, err := getReadDB(ctx)
	if err != nil {
		return nil, GlobalStats{}, err
	}
	defer release()
	args := append(entities.sourceArgs(), dimension, totals.Granularity, DimensionGlobal, totals.Start, totals.End)
	rows, err := conn.QueryContext(ctx, metricSourceCTE+`
SELECT e.value, MAX(l.value), SUM(total), SUM(blocked)
FROM metrics m JOIN entities e ON e.id=m.entity_id JOIN entities l ON l.id=m.entity_label_id
`+metricSourceWhere+` AND entity_id <> 0
GROUP BY entity_id HAVING SUM(total) > 0 OR SUM(blocked) > 0
UNION ALL
SELECT '', '', COALESCE(SUM(total), 0), COALESCE(SUM(blocked), 0) FROM metrics
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND bucket_start >= ? AND bucket_start <= ?`, args...)
	if err != nil {
		return nil, GlobalStats{}, fmt.Errorf("can't read top metrics snapshot: %w", err)
	}
	items, err := scanEntityMetrics(rows)
	if err != nil {
		return nil, GlobalStats{}, err
	}
	var global GlobalStats
	for i, item := range items {
		if item.Entity == "" {
			global.Total, global.Blocked = item.Total, item.Blocked
			items = slices.Delete(items, i, i+1)

			break
		}
	}

	return items, global, nil
}

// GetEntitySuggestions filters aggregated domain/client metrics and limits rows in SQL.
func GetEntitySuggestions(
	ctx context.Context, dimension string, source MetricRange, query string, limit int,
) ([]EntityMetric, error) {
	if limit <= 0 {
		return []EntityMetric{}, nil
	}
	conn, release, err := getReadDB(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	query = strings.ToLower(query)
	args := append(source.sourceArgs(), dimension, DimensionClient, dimension, query, query, limit)
	rows, err := conn.QueryContext(ctx, metricSourceCTE+`
SELECT entity, name, total, blocked
FROM (
  SELECT e.value AS entity,
    CASE WHEN ? = ? THEN COALESCE(NULLIF(MAX(l.value), ''), e.value) ELSE e.value END AS name,
    SUM(total) AS total, SUM(blocked) AS blocked
  FROM metrics m JOIN entities e ON e.id=m.entity_id JOIN entities l ON l.id=m.entity_label_id
`+metricSourceWhere+` AND entity_id <> 0
  GROUP BY entity_id
  HAVING SUM(total) > 0 OR SUM(blocked) > 0
)
WHERE instr(unicode_lower(entity), ?) > 0 OR instr(unicode_lower(name), ?) > 0
ORDER BY total DESC, name ASC, entity ASC
LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't search %s metrics: %w", TableMetrics, err)
	}

	return scanEntityMetrics(rows)
}

func scanEntityMetrics(rows *sql.Rows) ([]EntityMetric, error) {
	defer rows.Close()

	result := make([]EntityMetric, 0)

	for rows.Next() {
		var (
			entity  string
			label   string
			total   int64
			blocked int64
		)

		if err := rows.Scan(&entity, &label, &total, &blocked); err != nil {
			return nil, fmt.Errorf("can't aggregate %s metrics: %w", TableMetrics, err)
		}

		result = append(result, EntityMetric{
			Entity:  entity,
			Label:   label,
			Total:   uint64(total),   //nolint:gosec // counters are non-negative
			Blocked: uint64(blocked), //nolint:gosec // counters are non-negative
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("can't aggregate %s metrics: %w", TableMetrics, err)
	}

	return result, nil
}

// GetQueryTypeCounts aggregates query_type counters for a granularity and
// inclusive bucket range.
func GetQueryTypeCounts(granularity string, start, end int64) (map[string]uint64, error) {
	return GetQueryTypeCountsContext(context.Background(), granularity, start, end)
}

// GetQueryTypeCountsContext reads query-type counters while observing cancellation.
func GetQueryTypeCountsContext(ctx context.Context, granularity string, start, end int64) (map[string]uint64, error) {
	entities, err := GetTopEntitiesContext(ctx, DimensionQueryType, granularity, start, end)
	if err != nil {
		return nil, err
	}

	counts := make(map[string]uint64, len(entities))

	for _, entity := range entities {
		counts[entity.Entity] += entity.Total
	}

	return counts, nil
}
