package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Supported retention windows in months.
const (
	minRetentionMonths = 1
	maxRetentionMonths = 12
	cleanupBatchSize   = 512
)

// QueryLogEntry is a single parsed query log record destined for the query_logs table.
type QueryLogEntry struct {
	Timestamp        int64 // Unix milliseconds
	ClientIP         string
	ClientName       string
	Domain           string
	QueryType        string
	ResponseType     string
	Outcome          string // Kept in memory so field selection cannot change metric categories.
	Reason           string
	DurationMs       uint32
	MetricDurationMs uint32 // The measured latency is independent of the selected log fields.
}

// QueryLogReadEntry is a row from the query_logs table for read operations.
type QueryLogReadEntry struct {
	ID           int64
	Timestamp    int64
	ClientIP     string
	ClientName   string
	Domain       string
	QueryType    string
	ResponseType string
	Reason       string
	DurationMs   uint32
}

// QueryLogPage is a single page of query log entries ordered newest first.
// NextCursor is opaque to the caller and only set when HasMore is true.
type QueryLogPage struct {
	Entries    []*QueryLogReadEntry
	NextCursor string
	HasMore    bool
}

// CleanupResult reports the exclusive query-log cutoff and committed deletions.
type CleanupResult struct {
	Cutoff           time.Time
	QueryLogsDeleted int
	MetricsDeleted   int
}

// Keep bounded statements below SQLite's conservative 999-parameter limit.
const writeBatchSize = 64

const queryLogColumns = 9

const queryLogValues = `(?, ?, ?, ?, ?, ?, ?, ?, ?)`

const insertQueryLogSQL = `
INSERT INTO query_logs (timestamp, client_id, domain_id, query_type_code, query_type,
                        response_type_code, response_type, reason, duration_ms)
VALUES ` + queryLogValues

// BatchInsertQueryLogs bulk-inserts all provided entries into the query_logs
// table. When a batch is provided the insert is staged into it and not
// committed (the caller commits); otherwise the insert is committed
// immediately.
func BatchInsertQueryLogs(entries []*QueryLogEntry, batches ...Batch) error {
	return BatchInsertQueryLogsContext(context.Background(), entries, batches...)
}

// BatchInsertQueryLogsContext lets shutdown interrupt query log persistence.
func BatchInsertQueryLogsContext(ctx context.Context, entries []*QueryLogEntry, batches ...Batch) error {
	if len(entries) == 0 {
		return nil
	}

	insert := func(batch Batch) error {
		tx, refs := batch.tx, batch.references()
		clients := make([]referenceKey, 0, len(entries))
		domains := make([]referenceKey, 0, len(entries))
		for _, entry := range entries {
			clients = append(clients, referenceKey{entry.ClientIP, entry.ClientName})
			domains = append(domains, referenceKey{first: entry.Domain})
		}
		if err := resolveReferences(ctx, tx, clientTable, clients, refs.clients); err != nil {
			return err
		}
		if err := resolveReferences(ctx, tx, entityTable, domains, refs.entities); err != nil {
			return err
		}
		for start := 0; start < len(entries); start += writeBatchSize {
			chunk := entries[start:min(start+writeBatchSize, len(entries))]
			args := make([]any, 0, len(chunk)*queryLogColumns)
			for _, entry := range chunk {
				qcode, rcode := queryTypeCode(entry.QueryType), responseTypeCode(entry.ResponseType)
				args = append(args, entry.Timestamp, refs.clients[referenceKey{entry.ClientIP, entry.ClientName}],
					refs.entities[referenceKey{first: entry.Domain}],
					qcode, typeFallback(qcode, entry.QueryType), rcode, typeFallback(rcode, entry.ResponseType),
					entry.Reason, entry.DurationMs)
			}
			values := strings.TrimSuffix(strings.Repeat(queryLogValues+",", len(chunk)), ",")
			query := strings.Replace(insertQueryLogSQL, queryLogValues, values, 1)
			_, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("can't insert into %s: %w", TableQueryLogs, err)
			}
		}

		return nil
	}

	if len(batches) > 0 && batches[0].tx != nil {
		return insert(batches[0])
	}

	batch, err := NewBatchContext(ctx)
	if err != nil {
		return err
	}
	defer RollbackBatch(batch)
	if err := insert(batch); err != nil {
		return err
	}

	return CommitBatch(batch)
}

// queryLogFilter holds the optional filters for GetQueryLogsPage.
type queryLogFilter struct {
	search       string
	responseType string
	client       string
	questionType string
}

const searchPhrase = `('"'||search_tokens(?)||'"')`

// Start at the posting list so LIMIT and the cursor apply before fetching log rows.
// The sentinel cannot match a client token and avoids an empty MATCH expression.
const clientLogSource = `log_clients CROSS JOIN query_logs l ON l.id=log_clients.rowid
WHERE log_clients MATCH (SELECT coalesce(group_concat('c'||rowid,' OR '),'missing')
 FROM client_search WHERE client_search MATCH ` + searchPhrase + `)`

// Combined filters use the domain index to avoid materializing every log ID for a busy client.
const domainLogSource = `query_logs l INDEXED BY idx_query_logs_domain
WHERE domain_id IN (SELECT rowid FROM entity_search WHERE entity_search MATCH ` + searchPhrase + `)`

// queryLogsPageQuery builds the keyset page statement without an offset scan.
// Type-only filters can still scan all rows below the cursor.
func queryLogsPageQuery(cursor string, limit int, filter queryLogFilter) (string, []any, error) {
	var (
		builder strings.Builder
		args    []any
	)

	clientOnly := filter.client != "" && filter.search == ""
	orderID := "l.id"
	builder.WriteString(`
SELECT l.id, timestamp, c.ip, c.name, d.value, query_type_code, query_type,
       response_type_code, response_type, reason, duration_ms
FROM (SELECT l.id, timestamp, client_id, domain_id, query_type_code, query_type,
             response_type_code, response_type, reason, duration_ms FROM `)
	switch {
	case clientOnly:
		builder.WriteString(clientLogSource)
		args = append(args, filter.client)
		orderID = "log_clients.rowid"
	case filter.search != "":
		builder.WriteString(domainLogSource)
		args = append(args, filter.search)
	default:
		builder.WriteString("query_logs l WHERE 1 = 1")
	}

	if cursor != "" {
		pivotID, err := parseQueryLogsCursor(cursor)
		if err != nil {
			return "", nil, err
		}

		builder.WriteString(" AND " + orderID + " < ?")
		args = append(args, pivotID)
	}

	if filter.responseType != "" {
		builder.WriteString(" AND response_type_code = ? AND response_type = ?")
		code := responseTypeCode(filter.responseType)
		args = append(args, code, typeFallback(code, filter.responseType))
	}

	if filter.client != "" && filter.search != "" {
		builder.WriteString(` AND client_id IN (SELECT rowid FROM client_search
 WHERE client_search MATCH ` + searchPhrase + `)`)
		args = append(args, filter.client)
	}

	if filter.questionType != "" {
		builder.WriteString(" AND query_type_code = ? AND query_type = ?")
		code := queryTypeCode(filter.questionType)
		args = append(args, code, typeFallback(code, filter.questionType))
	}

	builder.WriteString(" ORDER BY " + orderID + " DESC LIMIT ?")
	args = append(args, limit+1)
	// Apply the page bound before decoding immutable dictionary references.
	builder.WriteString(`) l JOIN clients c ON c.id=l.client_id
JOIN entities d ON d.id=l.domain_id ORDER BY l.id DESC`)

	return builder.String(), args, nil
}

// GetQueryLogsPage returns a page of query log entries ordered newest first,
// using keyset pagination over the auto-increment primary key. A cursor is the
// string form of the last entry's id; the next page starts strictly below it.
// An empty cursor starts at the newest entry.
//
// The client filter matches either the resolved name or the raw IP, so
// suggestions and plain IP searches both work.
func GetQueryLogsPage(
	ctx context.Context,
	cursor string, limit int,
	search, responseType, client, questionType string,
) (*QueryLogPage, error) {
	if limit <= 0 {
		limit = 100
	}

	conn, release, err := getReadDB(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	query, args, err := queryLogsPageQuery(cursor, limit, queryLogFilter{
		search:       search,
		responseType: responseType,
		client:       client,
		questionType: questionType,
	})
	if err != nil {
		return nil, err
	}

	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read %s: %w", TableQueryLogs, err)
	}

	collected, err := scanQueryLogRows(rows)
	if err != nil {
		return nil, err
	}

	page := &QueryLogPage{Entries: collected}

	if len(collected) > limit {
		page.Entries = collected[:limit]
		page.HasMore = true
		page.NextCursor = formatQueryLogsCursor(page.Entries[limit-1])
	}

	return page, nil
}

// scanQueryLogRows decodes every row of a query_logs query.
func scanQueryLogRows(rows *sql.Rows) ([]*QueryLogReadEntry, error) {
	defer rows.Close()

	collected := make([]*QueryLogReadEntry, 0)

	for rows.Next() {
		var (
			entry        QueryLogReadEntry
			durationMs   int64
			qcode, rcode int
		)

		err := rows.Scan(
			&entry.ID, &entry.Timestamp, &entry.ClientIP, &entry.ClientName, &entry.Domain,
			&qcode, &entry.QueryType, &rcode, &entry.ResponseType, &entry.Reason, &durationMs,
		)
		if err != nil {
			return nil, fmt.Errorf("can't read %s: %w", TableQueryLogs, err)
		}

		entry.QueryType = queryTypeName(qcode, entry.QueryType)
		entry.ResponseType = responseTypeName(rcode, entry.ResponseType)
		entry.DurationMs = uint32(max(0, min(durationMs, int64(^uint32(0)))))

		collected = append(collected, &entry)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("can't read %s: %w", TableQueryLogs, err)
	}

	return collected, nil
}

func parseQueryLogsCursor(cursor string) (int64, error) {
	id, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid query logs cursor %q: %w", cursor, err)
	}

	return id, nil
}

func formatQueryLogsCursor(entry *QueryLogReadEntry) string {
	return strconv.FormatInt(entry.ID, 10)
}

// CleanUp deletes query logs older than the requested number of months (1-12,
// default 1). Metrics also cover the full dashboard window and aligned buckets.
// Global daily metrics and all_time counters are preserved for long-term totals.
func CleanUp(months int) (CleanupResult, error) {
	return CleanUpContext(context.Background(), months)
}

// CleanUpContext lets shutdown interrupt retention maintenance.
func CleanUpContext(ctx context.Context, months int) (CleanupResult, error) {
	return cleanUpContext(ctx, months, time.Now())
}

func cleanUpContext(ctx context.Context, months int, now time.Time) (CleanupResult, error) {
	cutoff := retentionCutoff(now, months)
	result := CleanupResult{Cutoff: cutoff}
	var err error
	result.QueryLogsDeleted, err = cleanupQueryLogs(ctx, cutoff)
	if err != nil {
		return result, err
	}
	// Preserve source day buckets until a failed rollup can be recovered.
	if err := MaintainWindowRollupsContext(ctx, now); err != nil {
		return result, err
	}
	result.MetricsDeleted, err = cleanupMetrics(ctx, cutoff, now)
	if err == nil {
		err = cleanupReferences(ctx)
	}

	return result, err
}

func retentionCutoff(now time.Time, months int) time.Time {
	year, month, day := now.Date()
	// Anchor on day one so AddDate cannot normalize past the target month.
	target := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).
		AddDate(0, -clampRetentionMonths(months), 0)
	lastDay := target.AddDate(0, 1, -1).Day()

	return time.Date(target.Year(), target.Month(), min(day, lastDay),
		now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
}

// clampRetentionMonths limits the retention window to the supported range.
func clampRetentionMonths(months int) int {
	if months < minRetentionMonths {
		return minRetentionMonths
	}

	if months > maxRetentionMonths {
		return maxRetentionMonths
	}

	return months
}

type queryLogCleanupCursor struct {
	timestamp int64
	id        int64
}

func cleanupQueryLogs(ctx context.Context, cutoff time.Time) (int, error) {
	conn, err := getDB()
	if err != nil {
		return 0, err
	}
	var maxID int64
	if err := conn.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM query_logs").Scan(&maxID); err != nil {
		return 0, fmt.Errorf("can't snapshot query_logs cleanup: %w", err)
	}
	cursor := queryLogCleanupCursor{timestamp: math.MinInt64}
	total := 0
	for {
		var deleted int
		err := WithWindowRollupUpdateContext(ctx, func() error {
			return withTxContext(ctx, func(tx *sql.Tx) error {
				var err error
				deleted, err = deleteExpiredQueryLogs(ctx, tx, cutoff, maxID, &cursor)

				return err
			})
		})
		if err != nil {
			return total, err
		}
		total += deleted
		if deleted < cleanupBatchSize {
			return total, nil
		}
	}
}

func deleteExpiredQueryLogs(
	ctx context.Context, tx *sql.Tx, cutoff time.Time, maxID int64, cursor *queryLogCleanupCursor,
) (int, error) {
	// The ID ceiling excludes concurrent inserts, including backdated entries.
	var next queryLogCleanupCursor
	err := tx.QueryRowContext(ctx, `SELECT timestamp, id FROM query_logs
WHERE timestamp < ? AND id <= ? AND (timestamp, id) > (?, ?)
ORDER BY timestamp, id LIMIT 1 OFFSET ?`,
		cutoff.UnixMilli(), maxID, cursor.timestamp, cursor.id, cleanupBatchSize-1).Scan(&next.timestamp, &next.id)
	if errors.Is(err, sql.ErrNoRows) {
		// The final partial batch uses the index in reverse, avoiding a sort of every full batch.
		err = tx.QueryRowContext(ctx, `SELECT timestamp, id FROM query_logs
WHERE timestamp < ? AND id <= ? AND (timestamp, id) > (?, ?)
ORDER BY timestamp DESC, id DESC LIMIT 1`,
			cutoff.UnixMilli(), maxID, cursor.timestamp, cursor.id).Scan(&next.timestamp, &next.id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("can't read query_logs cleanup boundary: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM query_logs WHERE id IN (
SELECT id FROM query_logs WHERE timestamp < ? AND id <= ? AND (timestamp, id) > (?, ?)
ORDER BY timestamp, id LIMIT ?)`, cutoff.UnixMilli(), maxID, cursor.timestamp, cursor.id, cleanupBatchSize)
	if err != nil {
		return 0, fmt.Errorf("can't delete expired query_logs: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("can't count expired query_logs: %w", err)
	}
	*cursor = next

	return int(deleted), nil
}

func cleanupMetrics(ctx context.Context, cutoff, now time.Time) (int, error) {
	// Short calendar months must still cover the full dashboard range and its source bucket.
	chartCutoff := now.Add(-time.Duration(window30dDays) * 24 * time.Hour).Truncate(time.Hour)
	if chartCutoff.Before(cutoff) {
		cutoff = chartCutoff
	}

	cutoffSec := cutoff.Unix()
	cutoffDay := DayBucket(cutoff)

	// The trailing 30-day rollup subtracts each day that leaves its window
	// from the day bucket of that day. Keep a safety margin of whole days so a
	// cleanup can never remove a day bucket before the rollup has expired it.
	rollupCutoff := DayBucket(
		now.AddDate(0, 0, -(window30dDays + rollupRetentionMarginDays)),
	)
	if rollupCutoff < cutoffDay {
		cutoffDay = rollupCutoff
	}

	total := 0

	// Resolve each granularity/dimension pair to one contiguous (kind_id, bucket_start) range.
	for _, granularity := range []string{GranularityMinute, GranularityHour} {
		for _, dimension := range cleanupDimensions {
			deleted, err := cleanupMetricBuckets(ctx, granularity, dimension, cutoffSec, now)
			total += deleted
			if err != nil {
				return total, err
			}
		}
	}

	for _, dimension := range cleanupDimensions {
		if dimension == DimensionGlobal {
			// Global daily metrics are the long-term history and are kept.
			continue
		}

		deleted, err := cleanupMetricBuckets(ctx, GranularityDay, dimension, cutoffDay, now)
		total += deleted
		if err != nil {
			return total, err
		}
	}

	return total, nil
}

// cleanupDimensions lists every dimension the writer creates, so cleanup can
// address each primary-key prefix without scanning the whole granularity.
//
//nolint:gochecknoglobals // immutable list
var cleanupDimensions = []string{
	DimensionGlobal,
	DimensionDomain,
	DimensionClient,
	DimensionQueryType,
}

type metricCleanupCursor struct {
	bucket int64
	entity int64
}

func cleanupMetricBuckets(
	ctx context.Context, granularity, dimension string, cutoff int64, now time.Time,
) (int, error) {
	conn, err := getDB()
	if err != nil {
		return 0, err
	}
	// Bound the work even if a writer keeps adding expired metric keys ahead of the cursor.
	var remaining int
	err = conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM metrics
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?) AND bucket_start < ?`,
		granularity, dimension, cutoff).Scan(&remaining)
	if err != nil {
		return 0, fmt.Errorf("can't snapshot expired %s metrics: %w", granularity, err)
	}
	cursor := metricCleanupCursor{bucket: math.MinInt64}
	total := 0
	for remaining > 0 {
		var deleted int
		err := WithWindowRollupUpdateContext(ctx, func() error {
			if !WindowRollupsReady() {
				if err := maintainWindowRollups(ctx, now); err != nil {
					return err
				}
			}

			return withTxContext(ctx, func(tx *sql.Tx) error {
				var err error
				deleted, err = deleteMetricBuckets(ctx, tx, granularity, dimension, cutoff,
					min(remaining, cleanupBatchSize), &cursor)

				return err
			})
		})
		if err != nil {
			return total, err
		}
		total += deleted
		remaining -= deleted
		if deleted == 0 {
			break
		}
	}

	return total, nil
}

func deleteMetricBuckets(
	ctx context.Context, tx *sql.Tx, granularity, dimension string, cutoff int64, limit int, cursor *metricCleanupCursor,
) (int, error) {
	var next metricCleanupCursor
	err := tx.QueryRowContext(ctx, `SELECT bucket_start, entity_id FROM metrics
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND bucket_start < ? AND (bucket_start, entity_id) >= (?, ?)
ORDER BY bucket_start, entity_id LIMIT 1 OFFSET ?`,
		granularity, dimension, cutoff, cursor.bucket, cursor.entity, limit-1).Scan(&next.bucket, &next.entity)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `SELECT bucket_start, entity_id FROM metrics
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND bucket_start < ? AND (bucket_start, entity_id) >= (?, ?)
ORDER BY bucket_start DESC, entity_id DESC LIMIT 1`,
			granularity, dimension, cutoff, cursor.bucket, cursor.entity).Scan(&next.bucket, &next.entity)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("can't read %s cleanup boundary: %w", granularity, err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM metrics
WHERE kind_id = (SELECT id FROM kinds WHERE granularity = ? AND dimension = ?)
  AND (bucket_start, entity_id) >= (?, ?) AND (bucket_start, entity_id) <= (?, ?)`,
		granularity, dimension, cursor.bucket, cursor.entity, next.bucket, next.entity)
	if err != nil {
		return 0, fmt.Errorf("can't delete expired %s metrics: %w", granularity, err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("can't delete expired %s metrics: %w", granularity, err)
	}
	*cursor = next

	return int(deleted), nil
}
