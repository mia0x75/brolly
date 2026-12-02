package querylog

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	. "github.com/onsi/gomega"

	. "github.com/onsi/ginkgo/v2"
)

type blockedConsoleOutput struct {
	data    bytes.Buffer
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockedConsoleOutput) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release

	return s.data.Write(p)
}

func TestLoggerWriterDoesNotBlockOnOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &blockedConsoleOutput{entered: make(chan struct{}), release: make(chan struct{})}
		writer := NewLoggerWriter()
		writer.logger = slog.New(slog.NewTextHandler(sink, nil))
		defer func() {
			close(sink.release)
			require.NoError(t, writer.Close())
		}()
		written := make(chan struct{})
		go func() {
			writer.Write(&LogEntry{QuestionName: "audit.example."})
			close(written)
		}()
		<-sink.entered
		synctest.Wait()
		select {
		case <-written:
		default:
			t.Fatal("console output blocked query logging admission")
		}
	})
}

func TestLoggerWriterBoundsAdmissionAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &blockedConsoleOutput{entered: make(chan struct{}), release: make(chan struct{})}
		writer := NewLoggerWriter()
		writer.logger = slog.New(slog.NewTextHandler(sink, nil))
		defer func() {
			close(sink.release)
			require.NoError(t, writer.Close())
		}()
		entry := &LogEntry{QuestionName: "audit.example."}
		writer.Write(entry)
		<-sink.entered
		for range defaultChanCap + 1 {
			writer.Write(entry)
		}
		require.Len(t, writer.queue, defaultChanCap)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.ErrorIs(t, writer.CloseContext(ctx), context.DeadlineExceeded)
		require.NotPanics(t, func() { writer.Write(entry) })
	})
}

func TestLoggerWriterSnapshotsQueuedEntries(t *testing.T) {
	sink := &blockedConsoleOutput{entered: make(chan struct{}), release: make(chan struct{})}
	writer := NewLoggerWriter()
	writer.logger = slog.New(slog.NewTextHandler(sink, nil))
	writer.Write(&LogEntry{QuestionName: "first.example."})
	<-sink.entered
	entry := &LogEntry{QuestionName: "before.example.", ClientNames: []string{"before-client"}}
	writer.Write(entry)
	entry.QuestionName = "after.example."
	entry.ClientNames[0] = "after-client"
	close(sink.release)
	require.NoError(t, writer.Close())
	output := sink.data.String()
	require.Contains(t, output, "before.example.")
	require.Contains(t, output, "before-client")
	require.NotContains(t, output, "after.example.")
	require.NotContains(t, output, "after-client")
}

func TestLoggerWriterConcurrentClose(t *testing.T) {
	writer := NewLoggerWriter()
	logger, _ := log.NewMockLogger()
	writer.logger = logger
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for range 100 {
				writer.Write(&LogEntry{QuestionName: "audit.example."})
			}
			assert.NoError(t, writer.Close())
		})
	}
	workers.Wait()
	require.NoError(t, NewLoggerWriter().Close())
}

var _ = Describe("LoggerWriter", func() {
	Describe("logger query log", func() {
		When("New log entry was created", func() {
			It("should be logged", func() {
				writer := NewLoggerWriter()
				logger, hook := log.NewMockLogger()
				writer.logger = logger.With("k", "v")

				writer.Write(&LogEntry{
					Start:      time.Now(),
					DurationMs: 20,
				})
				Expect(writer.Close()).Should(Succeed())

				Expect(hook.Records()).Should(HaveLen(1))
				Expect(hook.LastRecord().Message).Should(Equal("query resolved"))
			})
		})
	})

	Describe("LogEntryFields", func() {
		It("should return log fields", func() {
			entry := LogEntry{
				ClientIP:     "ip",
				DurationMs:   100,
				QuestionType: "qtype",
				ResponseCode: "rcode",
			}

			record := slog.NewRecord(time.Time{}, slog.LevelInfo, "", 0)
			record.AddAttrs(LogEntryFields(&entry)...)
			fields := log.RecordFields(record)

			Expect(fields).Should(HaveKeyWithValue("client_ip", entry.ClientIP))
			Expect(fields).Should(HaveKeyWithValue("duration_ms", entry.DurationMs))
			Expect(fields).Should(HaveKeyWithValue("question_type", entry.QuestionType))
			Expect(fields).Should(HaveKeyWithValue("response_code", entry.ResponseCode))

			Expect(fields).ShouldNot(HaveKey("client_names"))
			Expect(fields).ShouldNot(HaveKey("question_name"))
		})
	})

	DescribeTable("withoutZeroes",
		func(value any, isZero bool) {
			fields := withoutZeroes([]slog.Attr{slog.Any("a", value)})

			if isZero {
				Expect(fields).Should(BeEmpty())
			} else {
				Expect(fields).ShouldNot(BeEmpty())
			}
		},
		Entry("empty string",
			"",
			true),
		Entry("non-empty string",
			"something",
			false),
		Entry("zero int",
			0,
			true),
		Entry("non-zero int",
			1,
			false),
	)
})
