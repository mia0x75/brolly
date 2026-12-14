package querylog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/storage"
	"github.com/mia0x75/brolly/util"
)

const (
	loggerPrefixAsyncLogWriter = "asyncLogWriter"
	defaultChanCap             = 2000
	defaultBatchSize           = 100
	defaultFlushInterval       = 5 * time.Second
	ttlCleanupInterval         = 12 * time.Hour
	windowMaintenanceInterval  = time.Hour
)

const maxDurationMs = ^uint32(0)

// AsyncLogWriter uses a bounded queue and batch-size/timer flushing to write
// query logs and pre-aggregated metrics to SQLite together.
type AsyncLogWriter struct {
	ch            chan *storage.QueryLogEntry
	flushInterval time.Duration
	batchSize     int
	retention     config.QueryLogRetention
	done          chan struct{}
	mu            sync.RWMutex // protects admission while shutdown drains the queue
	closed        bool
	cancel        context.CancelFunc
	cancelFlush   context.CancelFunc
	workers       sync.WaitGroup
	closeErr      error // published when done closes
	dropped       atomic.Uint64
	failed        atomic.Uint64
	diagnostics   chan slog.Record
}

// NewAsyncLogWriter creates and starts an AsyncLogWriter. The underlying SQLite
// database is opened (or reused) before the consumer and maintenance workers start.
func NewAsyncLogWriter(ctx context.Context, dbPath string, retention config.QueryLogRetention,
	flushInterval time.Duration, batchSize int,
) (*AsyncLogWriter, error) {
	if err := storage.InitDBContext(ctx, dbPath); err != nil {
		return nil, err
	}

	if flushInterval <= 0 {
		flushInterval = defaultFlushInterval
	}

	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	rollupErr := storage.MaintainWindowRollupsContext(ctx, time.Now())
	if rollupErr != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("initialize window rollups: %w", rollupErr)
	}

	flushCtx, cancelFlush := context.WithCancel(context.WithoutCancel(ctx))
	ctx, cancel := context.WithCancel(ctx)
	w := &AsyncLogWriter{
		ch:            make(chan *storage.QueryLogEntry, defaultChanCap),
		flushInterval: flushInterval,
		batchSize:     batchSize,
		retention:     retention,
		done:          make(chan struct{}),
		cancel:        cancel,
		cancelFlush:   cancelFlush,
		diagnostics:   make(chan slog.Record, 1),
	}
	if rollupErr != nil {
		w.report(ctx, slog.LevelWarn, "window rollups unavailable; using day buckets", slog.Any("error", rollupErr))
	}

	w.workers.Go(func() { w.ttlCleanup(ctx) })
	w.workers.Go(func() { w.maintainWindows(ctx) })
	go w.logDiagnostics(ctx)
	go w.consume(ctx, flushCtx)

	return w, nil
}

// Write accepts a log entry and sends it to the channel in a non-blocking
// fashion. If the channel is full, the entry is dropped (same semantics as the
// old QueryLoggingResolver).
func (w *AsyncLogWriter) Write(entry *LogEntry) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return
	}

	e := &storage.QueryLogEntry{
		Timestamp:        entry.Start.UnixMilli(),
		ClientIP:         entry.ClientIP,
		ClientName:       strings.Join(entry.ClientNames, "; "),
		Domain:           util.ExtractDomainOnly(entry.QuestionName),
		QueryType:        entry.QuestionType,
		ResponseType:     entry.ResponseType,
		Outcome:          entry.Outcome,
		Reason:           entry.ResponseReason,
		DurationMs:       uint32(max(0, min(entry.DurationMs, int64(maxDurationMs)))),
		MetricDurationMs: uint32(max(0, min(entry.MetricDurationMs, int64(maxDurationMs)))),
	}

	select {
	case w.ch <- e:
	default:
		w.dropped.Add(1)
	}
}

// RecordError counts a query that failed before it could be turned into a log
// entry. The counter is folded into the next flush so it appears in the
// statistics as a failed query.
func (w *AsyncLogWriter) RecordError() {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return
	}

	w.failed.Add(1)
}

func (w *AsyncLogWriter) RecordDrop() {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return
	}

	w.dropped.Add(1)
}

// Close stops admission and waits for the final flush and storage workers.
// Every caller receives the same final flush error, if any.
func (w *AsyncLogWriter) Close() error {
	return w.CloseContext(context.Background())
}

// CloseContext bounds waiting for the final flush and storage workers.
// On timeout, an in-flight commit may still complete; Close waits for final cleanup.
func (w *AsyncLogWriter) CloseContext(ctx context.Context) error {
	stop := context.AfterFunc(ctx, w.cancelFlush)
	defer stop()
	if ctx.Err() != nil {
		w.cancelFlush()
	}
	w.stop()

	select {
	case <-w.done:
		return errors.Join(w.closeErr, ctx.Err())
	case <-ctx.Done():
		w.cancelFlush()

		return ctx.Err()
	}
}

func (w *AsyncLogWriter) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	w.cancel()
}

// consume implements the dual-trigger flush loop: entries are buffered in a
// slice and flushed when either batchSize is reached or the flushInterval
// timer fires. On context cancellation it drains the channel.
func (w *AsyncLogWriter) consume(ctx, flushCtx context.Context) {
	defer close(w.done)
	defer w.cancelFlush()
	defer w.workers.Wait()

	ticker := time.NewTicker(w.flushInterval)
	defer ticker.Stop()

	buf := make([]*storage.QueryLogEntry, 0, w.batchSize)
	agg := newAggregationMaps()
	flush := func() {
		if err := w.flushContext(flushCtx, buf, agg); err != nil {
			w.report(ctx, slog.LevelError, "query log flush failed; batch retained",
				slog.Any("error", err), slog.Int("entries", len(buf)))

			return
		}
		clear(buf)
		buf = buf[:0]
	}

	for {
		entries := w.ch
		if len(buf) >= w.batchSize {
			// Keep one failed batch; the bounded queue applies backpressure until the timer retries it.
			entries = nil
		}
		select {
		case entry := <-entries:
			buf = append(buf, entry)

			if len(buf) >= w.batchSize {
				flush()
				ticker.Reset(w.flushInterval)
			}

		case <-ticker.C:
			flush()

		case <-ctx.Done():
			w.stop()
			w.closeErr = w.drain(flushCtx, buf, agg)

			return
		}
	}
}

func (w *AsyncLogWriter) report(ctx context.Context, level slog.Level, message string, attrs ...slog.Attr) {
	if !log.Log().Enabled(ctx, level) {
		return
	}
	record := slog.NewRecord(time.Now(), level, message, 0)
	record.AddAttrs(attrs...)
	select {
	case w.diagnostics <- record:
	default:
	}
}

func (w *AsyncLogWriter) logDiagnostics(ctx context.Context) {
	logger := log.PrefixedLog(loggerPrefixAsyncLogWriter)
	// shortcut: a blocked sink retains one worker; use a cancellable sink if it must exit at shutdown.
	for {
		select {
		case record := <-w.diagnostics:
			if ctx.Err() != nil {
				return
			}
			_ = logger.Handler().Handle(ctx, record)
		case <-ctx.Done():
			return
		}
	}
}

// drain flushes the bounded queue once; a persistent storage failure must not cause an endless shutdown retry.
func (w *AsyncLogWriter) drain(ctx context.Context, buf []*storage.QueryLogEntry, agg *aggregationMaps) error {
	for {
		select {
		case entry := <-w.ch:
			buf = append(buf, entry)
		default:
			if err := w.flushContext(ctx, buf, agg); err != nil {
				return fmt.Errorf("final flush failed with %d unwritten query log entries: %w", len(buf), err)
			}

			return nil
		}
	}
}

// metricKey identifies one in-memory metric bucket.
type metricKey struct {
	dimension   string
	granularity string
	bucketStart int64
	entity      string
	label       string
}

// aggregationMaps holds the reusable in-memory pre-aggregation buckets. Every
// bucket is a storage.MetricsDelta, keyed by dimension, granularity, bucket and
// entity. A flush stages one row per key and commits logs + metrics together.
type aggregationMaps struct {
	metrics map[metricKey]*storage.MetricsDelta
}

func newAggregationMaps() *aggregationMaps {
	return &aggregationMaps{
		metrics: make(map[metricKey]*storage.MetricsDelta),
	}
}

func (a *aggregationMaps) reset() {
	clear(a.metrics)
}

// flushContext pre-aggregates the buffer in memory and writes all rows and metrics
// for the flush cycle into one storage batch, committing once so the cycle is
// atomic. Entries dropped because the channel was full and resolver failures
// recorded since the last flush are folded into the current bucket.
func (w *AsyncLogWriter) flushContext(
	ctx context.Context, buf []*storage.QueryLogEntry, agg *aggregationMaps,
) (err error) {
	agg.reset()
	dropped := w.dropped.Swap(0)
	failed := w.failed.Swap(0)

	if len(buf) == 0 && dropped == 0 && failed == 0 {
		return nil
	}
	defer func() {
		if err != nil {
			w.dropped.Add(dropped)
			w.failed.Add(failed)
		}
	}()

	return storage.WithCurrentWindowRollupsContext(ctx, func(now time.Time) error {
		agg.aggregate(buf, now)
		agg.addFailures(dropped, failed)

		batch, err := storage.NewBatchContext(ctx)
		if err != nil {
			return fmt.Errorf("create query log batch: %w", err)
		}
		defer storage.RollbackBatch(batch)

		if err := storage.BatchInsertQueryLogsContext(ctx, buf, batch); err != nil {
			return fmt.Errorf("insert query logs: %w", err)
		}

		if err := agg.persist(ctx, batch); err != nil {
			return fmt.Errorf("stage query log metrics: %w", err)
		}

		if err := storage.CommitBatch(batch); err != nil {
			return fmt.Errorf("commit query logs and metrics: %w", err)
		}

		return nil
	})
}

// addWindowDeltas folds one entry into the trailing window rollups. It is a
// no-op until the rollups have been built from the day buckets.
func (a *aggregationMaps) addWindowDeltas(
	domain string, ts, now time.Time, entity, label, category string, duration uint32,
) {
	if !storage.WindowRollupsReady() {
		return
	}

	for _, spec := range storage.WindowSpecs() {
		if !storage.InWindow(ts, now, spec.Days) {
			continue
		}

		if domain != "" {
			a.add(storage.DimensionDomain, spec.Granularity, 0, domain, domain, category, duration)
		}

		if entity != "" {
			a.add(storage.DimensionClient, spec.Granularity, 0, entity, label, category, duration)
		}
	}
}

// aggregate accumulates all entries of a batch into the in-memory counters.
func (a *aggregationMaps) aggregate(entries []*storage.QueryLogEntry, now time.Time) {
	for _, entry := range entries {
		a.addEntry(entry, now)
	}
}

func (a *aggregationMaps) addEntry(entry *storage.QueryLogEntry, now time.Time) {
	duration := entry.MetricDurationMs
	if duration == 0 {
		duration = entry.DurationMs
	}
	ts := time.UnixMilli(entry.Timestamp)
	responseType := entry.Outcome
	if responseType == "" {
		responseType = entry.ResponseType
	}
	category := storage.StatCategory(responseType)
	blocked := category == storage.StatBlocked

	entity, label := storage.ClientEntity(entry.ClientIP, entry.ClientName)

	for _, granularity := range []string{
		storage.GranularityMinute,
		storage.GranularityHour,
		storage.GranularityDay,
	} {
		bucket := storage.BucketStart(ts, granularity)

		a.add(storage.DimensionGlobal, granularity, bucket, "", "", category, duration)

		if entry.Domain != "" {
			a.add(storage.DimensionDomain, granularity, bucket, entry.Domain, entry.Domain,
				category, duration)
		}

		if entity != "" {
			a.add(storage.DimensionClient, granularity, bucket, entity, label, category, duration)
		}
	}

	// Trailing window rollups: one row per entity and window instead of one
	// row per entity and bucket. Only entries inside the window are folded in;
	// the maintenance job subtracts the days that leave the window.
	//
	// While the rollups are being rebuilt they are skipped: the rebuild reads
	// the day buckets, which already contain every committed entry.
	a.addWindowDeltas(entry.Domain, ts, now, entity, label, category, duration)

	a.add(storage.DimensionGlobal, storage.GranularityAllTime, 0,
		"", "", category, duration)

	qtype := entry.QueryType
	if qtype == "" {
		qtype = "UNKNOWN"
	}

	qtypeDelta := &storage.MetricsDelta{
		Total: 1,
	}
	if category == storage.StatError {
		qtypeDelta.Errors = 1
	} else {
		qtypeDelta.TotalLatencyMs = uint64(duration)
	}
	if blocked {
		qtypeDelta.Blocked = 1
	}

	a.addDelta(storage.DimensionQueryType, storage.GranularityDay,
		storage.DayBucket(ts), qtype, qtype, qtypeDelta)
	a.addDelta(storage.DimensionQueryType, storage.GranularityAllTime,
		0, qtype, qtype, qtypeDelta)
}

func (a *aggregationMaps) add(
	dimension, granularity string, bucketStart int64, entity, label, category string, durationMs uint32,
) {
	delta := &storage.MetricsDelta{
		Total:          1,
		TotalLatencyMs: uint64(durationMs),
	}

	switch category {
	case storage.StatCached:
		delta.Cached = 1
	case storage.StatForwarded:
		delta.Forwarded = 1
	case storage.StatBlocked:
		delta.Blocked = 1
	case storage.StatFiltered:
		delta.Filtered = 1
	case storage.StatLocal:
		delta.Local = 1
	case storage.StatError:
		delta.Errors = 1
		delta.TotalLatencyMs = 0
	default:
		delta.Other = 1
	}

	a.addDelta(dimension, granularity, bucketStart, entity, label, delta)
}

func (a *aggregationMaps) addDelta(
	dimension, granularity string, bucketStart int64, entity, label string, delta *storage.MetricsDelta,
) {
	key := metricKey{
		dimension:   dimension,
		granularity: granularity,
		bucketStart: bucketStart,
		entity:      entity,
		label:       label,
	}

	existing, ok := a.metrics[key]
	if !ok {
		existing = &storage.MetricsDelta{}
		a.metrics[key] = existing
	}

	existing.Add(*delta)
}

// addFailures folds dropped entries and resolver failures into the current
// global time buckets. They carry no latency and are counted exactly once in
// the total.
func (a *aggregationMaps) addFailures(dropped, failed uint64) {
	if dropped == 0 && failed == 0 {
		return
	}

	now := time.Now()

	for _, granularity := range []string{
		storage.GranularityMinute,
		storage.GranularityHour,
		storage.GranularityDay,
		storage.GranularityAllTime,
	} {
		bucket := storage.BucketStart(now, granularity)
		if granularity == storage.GranularityAllTime {
			bucket = 0
		}

		a.addDelta(storage.DimensionGlobal, granularity, bucket, "", "", &storage.MetricsDelta{
			Total:   dropped + failed,
			Dropped: dropped,
			Errors:  failed,
		})
	}
}

// persist stages every metric upsert into batch.
func (a *aggregationMaps) persist(ctx context.Context, batch storage.Batch) error {
	if len(a.metrics) == 0 {
		return nil
	}

	inputs := make([]storage.MetricInput, 0, len(a.metrics))

	for key, delta := range a.metrics {
		inputs = append(inputs, storage.MetricInput{
			Dimension:   key.dimension,
			Granularity: key.granularity,
			BucketStart: key.bucketStart,
			Entity:      key.entity,
			EntityLabel: key.label,
			Delta:       *delta,
		})
	}

	if err := storage.UpsertMetricsContext(ctx, batch, inputs); err != nil {
		return fmt.Errorf("persist metrics: %w", err)
	}

	return nil
}

// ttlCleanup runs the TTL cleanup at startup and periodically across all tables.
func (w *AsyncLogWriter) ttlCleanup(ctx context.Context) {
	cleanup := func() {
		result, err := storage.CleanUpContext(ctx, w.retention.EffectiveHistoryMonths())
		progress := fmt.Sprintf("Query logs before %s: %d purged. Metric records: %d purged.",
			result.Cutoff.Format(time.DateTime+" Z07:00"), result.QueryLogsDeleted, result.MetricsDeleted)
		if err != nil {
			w.report(ctx, slog.LevelError, fmt.Sprintf("History cleanup failed: %v. %s", err, progress))

			return
		}
		w.report(ctx, slog.LevelInfo, "History cleanup completed. "+progress)
	}

	ticker := time.NewTicker(ttlCleanupInterval)
	defer ticker.Stop()

	// Run once at startup so restarts shorter than the cleanup interval still
	// enforce the retention window.
	cleanup()

	for {
		select {
		case <-ticker.C:
			cleanup()

		case <-ctx.Done():
			return
		}
	}
}

// maintainWindows keeps the trailing window rollups in sync. The first run
// rebuilds them from the day buckets (an upgrade), later runs only subtract the
// days that leave the window.
func (w *AsyncLogWriter) maintainWindows(ctx context.Context) {
	maintain := func() {
		if err := storage.MaintainWindowRollupsContext(ctx, time.Now()); err != nil {
			w.report(ctx, slog.LevelError, fmt.Sprintf("window rollup maintenance failed: %v", err))
		}
	}

	ticker := time.NewTicker(windowMaintenanceInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			maintain()

		case <-ctx.Done():
			return
		}
	}
}
