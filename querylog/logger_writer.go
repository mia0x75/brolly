package querylog

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/mia0x75/brolly/log"
)

const loggerPrefixLoggerWriter = "queryLog"

type LoggerWriter struct {
	logger *slog.Logger
	queue  chan []slog.Attr
	done   chan struct{}
	start  sync.Once
	mu     sync.RWMutex
	closed bool
}

func NewLoggerWriter() *LoggerWriter {
	return &LoggerWriter{
		logger: log.PrefixedLog(loggerPrefixLoggerWriter),
		queue:  make(chan []slog.Attr, defaultChanCap),
		done:   make(chan struct{}),
	}
}

func (d *LoggerWriter) Write(entry *LogEntry) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed || !d.logger.Enabled(context.TODO(), slog.LevelInfo) {
		return
	}
	d.start.Do(func() { go d.consume() })

	// Snapshot the entry before admission; callers retain ownership of it.
	select {
	case d.queue <- LogEntryFields(entry):
	default:
		// Drop excess logs rather than delaying DNS responses behind a stalled sink.
	}
}

func (d *LoggerWriter) consume() {
	defer close(d.done)
	// shortcut: a blocked sink retains one worker; use a cancellable sink if it must exit at shutdown.
	for fields := range d.queue {
		d.logger.LogAttrs(context.TODO(), slog.LevelInfo, "query resolved", fields...)
	}
}

func (d *LoggerWriter) Close() error {
	return d.CloseContext(context.Background())
}

func (d *LoggerWriter) CloseContext(ctx context.Context) error {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.queue)
		d.start.Do(func() { close(d.done) })
	}
	d.mu.Unlock()

	select {
	case <-d.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *LoggerWriter) RecordError() {
	// Nothing to do
}

func (d *LoggerWriter) RecordDrop() {}

func LogEntryFields(entry *LogEntry) []slog.Attr {
	return withoutZeroes([]slog.Attr{
		slog.String("client_ip", entry.ClientIP),
		slog.String("client_names", strings.Join(entry.ClientNames, "; ")),
		slog.String("response_reason", entry.ResponseReason),
		slog.String("response_type", entry.ResponseType),
		slog.String("response_code", entry.ResponseCode),
		slog.String("question_name", entry.QuestionName),
		slog.String("question_type", entry.QuestionType),
		slog.String("answer", entry.Answer),
		slog.Int64("duration_ms", entry.DurationMs),
		slog.String("instance", entry.BrollyInstance),
	})
}

func withoutZeroes(fields []slog.Attr) []slog.Attr {
	return slices.DeleteFunc(fields, func(attr slog.Attr) bool {
		return attr.Value.Kind() == slog.KindString && attr.Value.String() == "" ||
			attr.Value.Kind() == slog.KindInt64 && attr.Value.Int64() == 0
	})
}
