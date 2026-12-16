package resolver

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/querylog"
	"github.com/mia0x75/brolly/stats"
	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/mia0x75/brolly/cache/stringcache"
	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestIgnoredClientsMatchesClientIdentifiers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, ip string
		names    []string
		want     bool
	}{
		{name: "literal name", names: []string{"LAPTOP"}, want: true},
		{name: "glob", names: []string{"office-ap"}, want: true},
		{name: "address", ip: "192.0.2.10", want: true},
		{name: "mapped address", ip: "::ffff:192.0.2.10", want: true},
		{name: "network", ip: "192.0.2.70", want: true},
		{name: "network as literal name", ip: "198.51.100.1", names: []string{"192.0.2.64/28"}, want: true},
		{name: "FQDN", names: []string{"HOST.EXAMPLE"}, want: true},
		{name: "unknown", ip: "198.51.100.1", names: []string{"phone"}},
		{name: "no identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, hook := log.NewMockLogger()
			matcher := newIgnoredClients([]string{"laptop", "*-ap", "192.0.2.10", "192.0.2.64/28", "host.example", "[", " "}, logger)
			require.Equal(t, tc.want, matcher.matches(&Request{ClientIP: net.ParseIP(tc.ip), ClientNames: tc.names}))
			require.Len(t, hook.Messages(), 2)
		})
	}
}

func TestNewQueryLoggingResolverCanceledContext(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	for _, tt := range []struct {
		name     string
		expired  bool
		attempts int
		wantErr  error
	}{
		{name: "canceled", attempts: 3, wantErr: context.Canceled},
		{name: "expired", expired: true, attempts: 3, wantErr: context.DeadlineExceeded},
		{name: "unlimited", attempts: 0, wantErr: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := canceled
			if tt.expired {
				ctx = expired
			}
			logging, err := NewQueryLoggingResolver(ctx, config.QueryLog{
				Type: config.QueryLogTypeConsole, CreationAttempts: tt.attempts,
			})
			if logging != nil {
				t.Cleanup(func() { require.NoError(t, logging.CloseContext(ctx)) })
			}
			require.ErrorIs(t, err, tt.wantErr)
			require.Nil(t, logging)
		})
	}
}

func TestNewQueryLoggingResolverRetryDeadline(t *testing.T) {
	target := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(target, nil, 0o600))

	for _, tt := range []struct {
		name     string
		attempts int
	}{
		{name: "bounded", attempts: 3},
		{name: "unlimited", attempts: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				started := time.Now()
				logging, err := NewQueryLoggingResolver(ctx, config.QueryLog{
					Type:             config.QueryLogTypeSqlite,
					Target:           config.Secret(filepath.Join(target, "querylog.db")),
					CreationAttempts: tt.attempts,
					CreationCooldown: config.Duration(time.Hour),
				})
				if logging != nil {
					t.Cleanup(func() { require.NoError(t, logging.Close()) })
				}
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Nil(t, logging)
				require.Equal(t, time.Second, time.Since(started))
			})
		})
	}
}

func TestNewQueryLoggingResolverWriterFailureFallback(t *testing.T) {
	target := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(target, nil, 0o600))

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		logging, err := NewQueryLoggingResolver(t.Context(), config.QueryLog{
			Type:             config.QueryLogTypeSqlite,
			Target:           config.Secret(filepath.Join(target, "querylog.db")),
			CreationAttempts: 3,
			CreationCooldown: config.Duration(time.Second),
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, logging.Close()) })
		require.Equal(t, config.QueryLogTypeConsole, logging.cfg.Type)
		require.IsType(t, &querylog.LoggerWriter{}, logging.writer)
		require.Equal(t, 2*time.Second, time.Since(started))
	})
}

func TestNumericQueryTypesRemainDistinct(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	writer, err := querylog.NewAsyncLogWriter(t.Context(), filepath.Join(t.TempDir(), "numeric-types.db"),
		config.QueryLogRetention{}, time.Hour, 100)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	logging := &QueryLoggingResolver{configurable: withConfig(&config.QueryLog{
		Fields: []config.QueryLogField{config.QueryLogFieldQuestion},
	})}
	collector := stats.NewCollector()
	for _, code := range []uint16{65400, 65401} {
		request := &Request{Req: &dns.Msg{Question: []dns.Question{{
			Name: "numeric-type.test.", Qtype: code, Qclass: dns.ClassINET,
		}}}}
		response := &Response{RType: ResponseTypeRESOLVED, Res: new(dns.Msg)}
		entry := logging.createLogEntry(request, response, time.Now(), 1, true)
		writer.Write(entry)
		collector.Record(buildSample(request, response, nil))
	}
	require.NoError(t, writer.Close())
	counts, err := storage.GetQueryTypeCounts(storage.GranularityAllTime, 0, 0)
	require.NoError(t, err)
	require.Equal(t, map[string]uint64{"TYPE65400": 1, "TYPE65401": 1}, counts)
	require.Equal(t, map[string]int64{"TYPE65400": 1, "TYPE65401": 1}, collector.Snapshot().ByQueryType)
	for _, name := range []string{"TYPE65400", "TYPE65401"} {
		t.Run(name, func(t *testing.T) {
			page, err := storage.GetQueryLogsPage(t.Context(), "", 10, "", "", "", name)
			require.NoError(t, err)
			require.Len(t, page.Entries, 1)
			require.Equal(t, name, page.Entries[0].QueryType)
		})
	}
}

func TestOmittedDurationPreservesLatency(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	w, err := querylog.NewAsyncLogWriter(t.Context(), filepath.Join(t.TempDir(), "latency.db"),
		config.QueryLogRetention{}, time.Hour, 100)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	cfg := &config.QueryLog{Fields: []config.QueryLogField{config.QueryLogFieldQuestion}}
	r := &QueryLoggingResolver{configurable: withConfig(cfg)}
	request := newRequest("latency.test.", A)
	response := &Response{RType: ResponseTypeRESOLVED, Res: new(dns.Msg)}
	w.Write(r.createLogEntry(request, response, time.Now(), 40, false))
	cfg.Fields = append(cfg.Fields, config.QueryLogFieldDuration)
	w.Write(r.createLogEntry(request, response, time.Now(), 20, false))
	require.NoError(t, w.Close())
	page, err := storage.GetQueryLogsPage(t.Context(), "", 2, "", "", "", "")
	require.NoError(t, err)
	require.Len(t, page.Entries, 2)
	require.EqualValues(t, 20, page.Entries[0].DurationMs)
	require.Zero(t, page.Entries[1].DurationMs)
	global, err := storage.GetGlobalStats(storage.GranularityAllTime, 0)
	require.NoError(t, err)
	require.EqualValues(t, 30, global.AverageResponseMs())
}

type countedLogAnswer struct {
	dns.RR

	formats *int
}

func (a countedLogAnswer) String() string {
	*a.formats++

	return a.RR.String()
}

func TestQueryLogAnswerFormatting(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    config.QueryLogType
		ignored bool
		privacy bool
		level   slog.Level
		formats int
	}{
		{name: "sqlite", kind: config.QueryLogTypeSqlite, level: slog.LevelInfo},
		{name: "sqlite debug", kind: config.QueryLogTypeSqlite, level: slog.LevelDebug},
		{name: "console", kind: config.QueryLogTypeConsole, level: slog.LevelInfo, formats: 1},
		{name: "console privacy", kind: config.QueryLogTypeConsole, privacy: true, level: slog.LevelInfo, formats: 1},
		{name: "ignored sqlite debug", kind: config.QueryLogTypeSqlite, ignored: true, level: slog.LevelDebug, formats: 1},
		{
			name: "ignored sqlite debug privacy", kind: config.QueryLogTypeSqlite, ignored: true, privacy: true,
			level: slog.LevelDebug, formats: 1,
		},
		{name: "ignored sqlite info", kind: config.QueryLogTypeSqlite, ignored: true, level: slog.LevelInfo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(log.SaveSettings(log.Log()))
			log.SetLevel(log.Log(), tc.level)
			log.SetOutput(log.Log(), io.Discard)
			recorder, stop := log.Capture(log.Log())
			t.Cleanup(stop)
			privacy := util.LogPrivacy.Load()
			util.LogPrivacy.Store(tc.privacy)
			t.Cleanup(func() { util.LogPrivacy.Store(privacy) })
			formats := 0
			answer, err := dns.NewRR(`answer.test. 60 IN TXT "visible-answer"`)
			require.NoError(t, err)
			response := &Response{RType: ResponseTypeRESOLVED, Res: &dns.Msg{Answer: []dns.RR{
				countedLogAnswer{RR: answer, formats: &formats},
			}}}
			if tc.ignored {
				response.RType = ResponseTypeSPECIAL
			}
			cfg := &config.QueryLog{Type: tc.kind, Fields: []config.QueryLogField{config.QueryLogFieldResponseAnswer}}
			cfg.Ignore.SUDN = tc.ignored
			r := &QueryLoggingResolver{configurable: withConfig(cfg), writer: querylog.NewNoneWriter()}
			if tc.kind == config.QueryLogTypeConsole {
				r.writer = querylog.NewLoggerWriter()
			}
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			next := new(mockResolver)
			next.On("Resolve", mock.Anything).Return(response, nil).Once()
			r.Next(next)
			_, err = r.Resolve(t.Context(), newRequest("answer.test.", dns.Type(dns.TypeTXT)))
			require.NoError(t, err)
			require.NoError(t, r.Close())
			require.Equal(t, tc.formats, formats)
			if tc.formats != 0 {
				logged := log.RecordFields(recorder.LastRecord())["answer"]
				if tc.privacy {
					require.Contains(t, logged, "*******-******")
					require.NotContains(t, logged, "visible-answer")
				} else {
					require.Contains(t, logged, "visible-answer")
				}
			}
		})
	}
}

type SlowMockWriter struct {
	entries []*querylog.LogEntry
}

func (m *SlowMockWriter) Write(entry *querylog.LogEntry) {
	m.entries = append(m.entries, entry)

	time.Sleep(100 * time.Millisecond)
}

var _ = Describe("QueryLoggingResolver", func() {
	var (
		sut        *QueryLoggingResolver
		sutConfig  config.QueryLog
		err        error
		m          *mockResolver
		mockRType  ResponseType
		mockAnswer *dns.Msg

		ctx      context.Context
		cancelFn context.CancelFunc
	)

	Describe("Type", func() {
		It("follows conventions", func() {
			expectValidResolverType(sut)
		})
	})

	BeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)

		sutConfig, err = config.WithDefaults[config.QueryLog]()
		Expect(err).Should(Succeed())

		mockRType = ResponseTypeRESOLVED
		mockAnswer = new(dns.Msg)
	})

	JustBeforeEach(func() {
		if len(sutConfig.Fields) == 0 {
			sutConfig.SetDefaults() // not called when using a struct literal
		}

		sut, err = NewQueryLoggingResolver(ctx, sutConfig)
		Expect(err).Should(Succeed())
		DeferCleanup(sut.Close)

		m = &mockResolver{
			ResolveFn: func(context.Context, *Request) (*Response, error) {
				return &Response{RType: mockRType, Res: mockAnswer, Reason: "reason"}, nil
			},
		}

		m.On("Resolve", mock.Anything).Return(autoAnswer, nil)

		sut.Next(m)
	})

	Describe("IsEnabled", func() {
		It("is true", func() {
			Expect(sut.IsEnabled()).Should(BeTrue())
		})
	})

	Describe("LogConfig", func() {
		It("should log something", func() {
			logger, hook := log.NewMockLogger()

			sut.LogConfig(logger)

			Expect(hook.Records()).ShouldNot(BeEmpty())
		})
	})

	Describe("Process request", func() {
		When("Resolver has no configuration", func() {
			BeforeEach(func() {
				sutConfig = config.QueryLog{
					CreationAttempts: 1,
					CreationCooldown: config.Duration(time.Millisecond),
				}
			})
			It("should process request without query logging", func() {
				Expect(sut.writer).Should(BeAssignableToTypeOf(&querylog.LoggerWriter{}))

				Expect(sut.Resolve(ctx, newRequest("example.com", A))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				m.AssertExpectations(GinkgoT())
			})
		})

		When("type is none", func() {
			BeforeEach(func() {
				sutConfig = config.QueryLog{
					Type:             config.QueryLogTypeNone,
					CreationAttempts: 1,
					CreationCooldown: config.Duration(time.Millisecond),
				}
			})
			It("should pass the request through without building a log entry", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "192.168.178.25", "client1"))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				m.AssertExpectations(GinkgoT())
			})
		})

		Describe("ignore", func() {
			var ignored *log.Recorder

			JustBeforeEach(func() {
				// Stop background goroutines
				cancelFn()

				ctx, cancelFn = context.WithCancel(context.Background())
				DeferCleanup(cancelFn)

				// Capture ignored logs
				{
					var logger *slog.Logger

					logger, ignored = log.NewMockLogger()
					ctx, _ = log.NewCtx(ctx, logger)
				}
			})

			Describe("SUDN", func() {
				JustBeforeEach(func() {
					sut.cfg.Ignore.SUDN = true
				})

				It("should not log SUDN responses", func() {
					mockRType = ResponseTypeSPECIAL

					_, err := sut.Resolve(ctx, newRequestWithClient("example.com.", A, "192.168.178.25", "client1"))
					Expect(err).Should(Succeed())

					Expect(ignored.Records()).Should(HaveLen(1))
					Expect(ignored.Messages()).Should(ContainElement(ContainSubstring("ignored querylog entry")))
				})

				It("should log other responses", func() {
					mockRType = ResponseTypeBLOCKED

					_, err := sut.Resolve(ctx, newRequestWithClient("example.com.", A, "192.168.178.25", "client1"))
					Expect(err).Should(Succeed())

					Expect(ignored.Records()).Should(BeEmpty())
				})
			})

			Describe("Domains", func() {
				BeforeEach(func() {
					sutConfig.Ignore.Domains = []string{"ignored.example.com", "*.noisy.lan"}
				})

				It("should not log a matching exact domain", func() {
					_, err := sut.Resolve(ctx,
						newRequestWithClient("ignored.example.com.", A, "192.168.178.25", "client1"))
					Expect(err).Should(Succeed())

					Expect(ignored.Messages()).Should(ContainElement(ContainSubstring("ignored querylog entry")))
				})

				It("should not log a matching wildcard domain", func() {
					_, err := sut.Resolve(ctx,
						newRequestWithClient("host.noisy.lan.", A, "192.168.178.25", "client1"))
					Expect(err).Should(Succeed())

					Expect(ignored.Messages()).Should(ContainElement(ContainSubstring("ignored querylog entry")))
				})

				It("should log a non-matching domain", func() {
					_, err := sut.Resolve(ctx,
						newRequestWithClient("example.com.", A, "192.168.178.25", "client1"))
					Expect(err).Should(Succeed())

					Expect(ignored.Records()).Should(BeEmpty())
				})
			})

			Describe("Clients", func() {
				BeforeEach(func() {
					sutConfig.Ignore.Clients = []string{"192.168.178.1", "10.0.0.0/24", "printer", "*-ap"}
				})

				It("should not log a matching client IP", func() {
					_, err := sut.Resolve(ctx,
						newRequestWithClient("example.com.", A, "192.168.178.1", "client1"))
					Expect(err).Should(Succeed())

					Expect(ignored.Messages()).Should(ContainElement(ContainSubstring("ignored querylog entry")))
				})

				It("should not log a matching client CIDR", func() {
					_, err := sut.Resolve(ctx,
						newRequestWithClient("example.com.", A, "10.0.0.42", "client1"))
					Expect(err).Should(Succeed())

					Expect(ignored.Messages()).Should(ContainElement(ContainSubstring("ignored querylog entry")))
				})

				It("should not log a matching exact client name", func() {
					_, err := sut.Resolve(ctx,
						newRequestWithClient("example.com.", A, "192.0.2.1", "printer"))
					Expect(err).Should(Succeed())

					Expect(ignored.Messages()).Should(ContainElement(ContainSubstring("ignored querylog entry")))
				})

				It("should not log a matching client name wildcard", func() {
					_, err := sut.Resolve(ctx,
						newRequestWithClient("example.com.", A, "192.0.2.1", "printer-ap"))
					Expect(err).Should(Succeed())

					Expect(ignored.Messages()).Should(ContainElement(ContainSubstring("ignored querylog entry")))
				})

				It("should log a non-matching client", func() {
					_, err := sut.Resolve(ctx,
						newRequestWithClient("example.com.", A, "192.0.2.1", "client1"))
					Expect(err).Should(Succeed())

					Expect(ignored.Records()).Should(BeEmpty())
				})
			})
		})
	})

	Describe("GetQueryLoggingWriter", func() {
		var directory string
		BeforeEach(func() {
			Expect(storage.CloseDB()).Should(Succeed())
			directory, err = os.MkdirTemp(GinkgoT().TempDir(), "writer-")
			Expect(err).Should(Succeed())
			DeferCleanup(func() {
				closeErr := storage.CloseDB()
				removeErr := os.RemoveAll(directory)
				Expect(closeErr).Should(Succeed())
				Expect(removeErr).Should(Succeed())
			})
		})
		AfterEach(func() {
			page, err := storage.GetQueryLogsPage(ctx, "", 10, "", "", "", "")
			Expect(err).Should(Succeed())
			Expect(page.Entries).Should(HaveLen(1))
		})
		It("creates an async log writer when the type is omitted", func() {
			dbPath := filepath.Join(directory, "querylog.db")

			writer, err := GetQueryLoggingWriter(ctx, config.QueryLog{
				Target:        config.Secret(dbPath),
				FlushInterval: config.Duration(time.Millisecond),
			}, "test-instance")

			Expect(err).Should(Succeed())
			closer, ok := writer.(io.Closer)
			Expect(ok).Should(BeTrue())
			DeferCleanup(func() { Expect(closer.Close()).Should(Succeed()) })
			Expect(writer).Should(BeAssignableToTypeOf(&querylog.AsyncLogWriter{}))
			writer.Write(&querylog.LogEntry{Start: time.Now(), ClientIP: "192.0.2.1"})
			Expect(closer.Close()).Should(Succeed())
		})

		It("creates an async log writer for sqlite type", func() {
			dbPath := filepath.Join(directory, "querylog.db")

			writer, err := GetQueryLoggingWriter(ctx, config.QueryLog{
				Type:          config.QueryLogTypeSqlite,
				Target:        config.Secret(dbPath),
				FlushInterval: config.Duration(time.Millisecond),
			}, "test-instance")

			Expect(err).Should(Succeed())
			closer, ok := writer.(io.Closer)
			Expect(ok).Should(BeTrue())
			DeferCleanup(func() { Expect(closer.Close()).Should(Succeed()) })
			Expect(writer).ShouldNot(BeNil())
			Expect(writer).Should(BeAssignableToTypeOf(&querylog.AsyncLogWriter{}))
			writer.Write(&querylog.LogEntry{Start: time.Now(), ClientIP: "192.0.2.2"})
			Expect(closer.Close()).Should(Succeed())
		})
	})

	Describe("client identity with omitted names", func() {
		DescribeTable("preserves explicitly enabled client names",
			func(name string) {
				sut.cfg.Fields = []config.QueryLogField{config.QueryLogFieldClientName}
				entry := sut.createLogEntry(newRequestWithClient("example.com.", A, "192.0.2.1", name),
					&Response{}, time.Now(), 0, true)
				Expect(entry.ClientNames).Should(Equal([]string{name}))
			},
			Entry("ordinary name", "client-name"),
			Entry("literal none name", "none"),
		)

		It("persists separate client metrics using IP fallback", func() {
			Expect(storage.CloseDB()).Should(Succeed())
			path := filepath.Join(GinkgoT().TempDir(), "clients.db")
			DeferCleanup(func() { Expect(storage.CloseDB()).Should(Succeed()) })
			cfg, err := config.WithDefaults[config.QueryLog]()
			Expect(err).Should(Succeed())
			cfg.Target = config.Secret(path)
			cfg.Fields = []config.QueryLogField{config.QueryLogFieldClientIP, config.QueryLogFieldResponseReason}
			logging, err := NewQueryLoggingResolver(ctx, cfg)
			Expect(err).Should(Succeed())
			DeferCleanup(func() { Expect(logging.Close()).Should(Succeed()) })
			logging.Next(m)
			startDay := storage.DayBucket(time.Now())
			for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
				_, err := logging.Resolve(ctx, newRequestWithClient("example.com.", A, ip, "hidden-name"))
				Expect(err).Should(Succeed())
			}
			Expect(logging.Close()).Should(Succeed())
			page, err := storage.GetQueryLogsPage(ctx, "", 10, "", "", "", "")
			Expect(err).Should(Succeed())
			Expect(page.Entries).Should(HaveLen(2))
			for _, entry := range page.Entries {
				Expect(entry.ClientName).Should(BeEmpty())
			}
			day := storage.DayBucket(time.Now())
			entities, err := storage.GetTopEntities(storage.DimensionClient, storage.GranularityDay, startDay, day)
			Expect(err).Should(Succeed())
			Expect(entities).Should(HaveLen(2))
			Expect([]string{entities[0].Entity, entities[1].Entity}).Should(ConsistOf("192.0.2.1", "192.0.2.2"))
			for _, entity := range entities {
				Expect(entity.Total).Should(Equal(uint64(1)))
			}
		})
	})

	Describe("response reason of a log entry", func() {
		BeforeEach(func() {
			sutConfig.Fields = []config.QueryLogField{config.QueryLogFieldResponseReason}
		})

		It("writes a reason without a label as it is", func() {
			entry := sut.createLogEntry(
				newRequestWithClient("example.com.", A, "192.168.178.25", "client1"),
				&Response{RType: ResponseTypeCACHED, Res: mockAnswer, Reason: "CACHED"},
				time.Now(), 0, true,
			)

			Expect(entry.ResponseReason).Should(Equal("CACHED"))
		})

		When("log privacy is enabled", func() {
			BeforeEach(func() {
				util.LogPrivacy.Store(true)
				DeferCleanup(func() { util.LogPrivacy.Store(false) })
			})

			It("writes the label of a blocked reason, without the matched rule", func() {
				entry := sut.createLogEntry(
					newRequestWithClient("example.com.", A, "192.168.178.25", "client1"),
					&Response{
						RType: ResponseTypeBLOCKED, Res: mockAnswer,
						Reason: "BLOCKED (ads: example.com)", ReasonLabel: "BLOCKED (ads)",
					},
					time.Now(), 0, true,
				)

				Expect(entry.ResponseReason).Should(Equal("BLOCKED (ads)"))
				Expect(entry.ResponseReason).ShouldNot(ContainSubstring("example"))
			})

			It("writes a reason without a label as it is", func() {
				entry := sut.createLogEntry(
					newRequestWithClient("example.com.", A, "192.168.178.25", "client1"),
					&Response{RType: ResponseTypeCACHED, Res: mockAnswer, Reason: "CACHED"},
					time.Now(), 0, true,
				)

				Expect(entry.ResponseReason).Should(Equal("CACHED"))
			})
		})
	})

	Describe("Hostname function tests", func() {
		It("should use the given file if it exists", func() {
			expected := "TestName"
			tmpFile := NewTmpFolder("hostname").CreateStringFile("filetest1", expected+" \n")

			Expect(readInstanceID(tmpFile.Path)).Should(Equal(expected))
		})

		It("should fallback to os.Hostname", func() {
			expected, err := os.Hostname()
			Expect(err).Should(Succeed())

			Expect(readInstanceID("/var/empty/nonexistent")).Should(Equal(expected))
		})
	})

	Describe("newIgnoreDomainsMatcher", func() {
		It("returns nil for an empty list", func() {
			logger, _ := log.NewMockLogger()
			Expect(newIgnoreDomainsMatcher(nil, logger)).Should(BeNil())
		})

		It("matches exact, wildcard and regex entries", func() {
			logger, _ := log.NewMockLogger()
			matcher := newIgnoreDomainsMatcher(
				[]string{"example.com", "*.lan", "/\\.arpa$/"}, logger,
			)
			Expect(matcher).ShouldNot(BeNil())

			groups := []string{queryLogIgnoreGroup}
			Expect(matcher.Contains("example.com", groups)).ShouldNot(BeEmpty())
			Expect(matcher.Contains("host.lan", groups)).ShouldNot(BeEmpty())
			Expect(matcher.Contains("1.0.0.10.in-addr.arpa", groups)).ShouldNot(BeEmpty())
			Expect(matcher.Contains("other.com", groups)).Should(BeEmpty())
		})

		It("warns and skips an invalid entry but keeps valid ones", func() {
			logger, hook := log.NewMockLogger()
			matcher := newIgnoreDomainsMatcher(
				[]string{"/[invalid(/", "example.com"}, logger,
			)

			Expect(matcher).ShouldNot(BeNil())
			Expect(matcher.Contains("example.com", []string{queryLogIgnoreGroup})).ShouldNot(BeEmpty())
			Expect(hook.Messages()).Should(ContainElement(ContainSubstring("invalid")))
		})

		It("warns and skips a lone slash entry without panicking", func() {
			logger, hook := log.NewMockLogger()

			var matcher stringcache.GroupedStringCache
			Expect(func() {
				matcher = newIgnoreDomainsMatcher([]string{"/", "example.com"}, logger)
			}).ShouldNot(Panic())

			Expect(matcher.Contains("example.com", []string{queryLogIgnoreGroup})).ShouldNot(BeEmpty())
			Expect(hook.Messages()).Should(ContainElement(ContainSubstring("invalid")))
		})

		It("warns and skips empty regex entries instead of matching every domain", func() {
			logger, hook := log.NewMockLogger()

			matcher := newIgnoreDomainsMatcher([]string{"//", "/ /", "example.com"}, logger)
			Expect(matcher).ShouldNot(BeNil())

			groups := []string{queryLogIgnoreGroup}
			// an empty regex would match everything; the entries must be rejected
			Expect(matcher.Contains("unrelated.example.net", groups)).Should(BeEmpty())
			Expect(matcher.Contains("example.com", groups)).ShouldNot(BeEmpty())
			Expect(hook.Messages()).Should(ContainElement(ContainSubstring("invalid")))
		})
	})
})
