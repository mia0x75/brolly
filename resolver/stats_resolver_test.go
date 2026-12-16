package resolver

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/evt"
	"github.com/mia0x75/brolly/lists"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/stats"

	. "github.com/mia0x75/brolly/helpertest"
	. "github.com/mia0x75/brolly/model"

	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type statsBlockingOutput struct {
	entered chan string
	release chan struct{}
}

func (w statsBlockingOutput) Write(p []byte) (int, error) {
	w.entered <- string(p)
	<-w.release

	return len(p), nil
}

func TestStatsOverflowDoesNotBlockDNS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := statsBlockingOutput{entered: make(chan string, 2), release: make(chan struct{})}
		release := sync.OnceFunc(func() { close(output.release) })
		defer release()
		logger := log.NewLogger(log.DefaultConfig())
		log.SetOutput(logger, output)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx, _ = log.NewCtx(ctx, logger)
		r := &StatsResolver{
			typed: withType("stats"), collector: stats.NewCollector(),
			samples: make(chan stats.Sample, 1),
		}
		r.samples <- stats.Sample{}
		backend := &mockResolver{}
		backend.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg), RType: ResponseTypeCACHED}, nil)
		r.Next(backend)
		finished := make(chan error, 1)
		go func() {
			_, err := r.Resolve(ctx, &Request{})
			finished <- err
		}()
		synctest.Wait()
		select {
		case err := <-finished:
			require.NoError(t, err)
		default:
			t.Error("DNS resolution blocked on the statistics overflow log")
			release()
			require.NoError(t, <-finished)
		}
		require.Equal(t, uint64(1), r.dropped.Load())
		// The consumer may wait on a slow sink, but producers must still return.
		done := make(chan struct{})
		go func() {
			r.consume(ctx)
			close(done)
		}()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case line := <-output.entered:
			require.Contains(t, line, "dropped 1 sample(s)")
		default:
			t.Error("the consumer did not report the cumulative drop count")
		}
		for range 10 {
			_, err := r.Resolve(ctx, &Request{})
			require.NoError(t, err)
		}
		require.Equal(t, uint64(10), r.dropped.Load())
		cancel()
		release()
		<-done
	})
}

func TestStatsOverflowReportsCumulativeDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, records := log.NewMockLogger()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx, _ = log.NewCtx(ctx, logger)
		r := &StatsResolver{
			typed: withType("stats"), collector: stats.NewCollector(),
			samples: make(chan stats.Sample, 1),
		}
		r.dropped.Add(17)
		done := make(chan struct{})
		go func() {
			r.consume(ctx)
			close(done)
		}()
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, records.Messages(), 1)
		require.Contains(t, records.Messages()[0], "dropped 17 sample(s)")
		r.dropped.Add(6)
		time.Sleep(time.Second / 2)
		synctest.Wait()
		require.Len(t, records.Messages(), 1)
		time.Sleep(time.Second / 2)
		synctest.Wait()
		require.Len(t, records.Messages(), 2)
		require.Contains(t, records.Messages()[1], "dropped 23 sample(s)")
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Len(t, records.Messages(), 2)
		require.Equal(t, uint64(23), r.dropped.Load())
		cancel()
		<-done
	})
}

var _ = Describe("StatsResolver", func() {
	var (
		sut *StatsResolver
		m   *mockResolver
	)

	Describe("Type", func() {
		It("follows conventions", func(ctx context.Context) {
			sut = NewStatsResolver(ctx, config.Statistics{Enable: true})
			expectValidResolverType(sut)
		})
	})

	Context("when enabled", func() {
		// start builds the SUT with the spec's context so Ginkgo tears down the
		// consumer goroutine and the event-bus subscriptions automatically when the
		// spec ends — no manual context.WithCancel/DeferCleanup needed.
		start := func(ctx context.Context) {
			sut = NewStatsResolver(ctx, config.Statistics{Enable: true})
			sut.Next(m)
		}

		BeforeEach(func() {
			m = &mockResolver{}
		})

		It("reports enabled", func(ctx context.Context) {
			start(ctx)

			Expect(sut.IsEnabled()).Should(BeTrue())
			Expect(sut.StatsEnabled()).Should(BeTrue())
		})

		It("records a resolved query", func(ctx context.Context) {
			start(ctx)
			m.On("Resolve", mock.Anything).Return(
				&Response{Res: new(dns.Msg), RType: ResponseTypeRESOLVED, Reason: "RESOLVED"}, nil,
			)

			_, err := sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.3.4", "client1"))
			Expect(err).Should(Succeed())

			Eventually(func() int64 {
				return sut.Stats().Summary.Queries
			}).Should(Equal(int64(1)))

			res := sut.Stats()
			Expect(res.ByResponseType).Should(HaveKeyWithValue("RESOLVED", int64(1)))
			Expect(namesOf(res.TopDomains)).Should(ContainElement("example.com"))
			Expect(namesOf(res.TopClients)).Should(ContainElement("client1"))
		})

		It("records a rate-limiter drop as dropped", func(ctx context.Context) {
			start(ctx)
			m.On("Resolve", mock.Anything).Return(nil, ErrRateLimited)

			_, err := sut.Resolve(ctx, newRequestWithClient("dropped.com.", A, "1.2.3.4", "client1"))
			Expect(err).Should(MatchError(ErrRateLimited))

			Eventually(func() int64 {
				return sut.Stats().Summary.Dropped
			}).Should(Equal(int64(1)))
		})

		It("records other errors as errors", func(ctx context.Context) {
			start(ctx)
			m.On("Resolve", mock.Anything).Return(nil, errors.New("boom"))

			_, err := sut.Resolve(ctx, newRequestWithClient("err.com.", A, "1.2.3.4", "client1"))
			Expect(err).Should(HaveOccurred())

			Eventually(func() int64 {
				return sut.Stats().Summary.Errors
			}).Should(Equal(int64(1)))
		})

		It("logs config", func(ctx context.Context) {
			start(ctx)
			logger, hook := log.NewMockLogger()
			sut.LogConfig(logger)
			Expect(hook.Records()).ShouldNot(BeEmpty())
		})

		It("updates cache entry count from the event bus", func(ctx context.Context) {
			start(ctx)
			evt.Bus().Publish(evt.CachingResultCacheChanged, 123)

			Eventually(func() int {
				return sut.Stats().CacheEntries
			}).Should(Equal(123))
		})

		It("updates list counts from the event bus", func(ctx context.Context) {
			start(ctx)
			evt.Bus().Publish(evt.BlockingCacheGroupChanged, lists.ListCacheTypeDenylist, "ads", 5000)

			Eventually(func() map[string]int {
				return sut.Stats().Lists.Denylist
			}).Should(HaveKeyWithValue("ads", 5000))
		})
	})

	Context("when disabled", func() {
		BeforeEach(func() {
			m = &mockResolver{}
			m.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg), RType: ResponseTypeRESOLVED}, nil)
		})

		It("is a pass-through and reports disabled", func(ctx context.Context) {
			sut = NewStatsResolver(ctx, config.Statistics{Enable: false})
			sut.Next(m)

			Expect(sut.StatsEnabled()).Should(BeFalse())

			_, err := sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.3.4", "client1"))
			Expect(err).Should(Succeed())

			Expect(sut.Stats().Summary.Queries).Should(Equal(int64(0)))
			m.AssertExpectations(GinkgoT())
		})
	})
})

func namesOf(in []stats.NameCount) []string {
	out := make([]string, 0, len(in))
	for _, nc := range in {
		out = append(out, nc.Name)
	}

	return out
}
