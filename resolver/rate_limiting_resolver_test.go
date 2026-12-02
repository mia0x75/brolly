package resolver

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/log"
	. "github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var _ = Describe("RateLimitingResolver", func() {
	var (
		sut       *RateLimitingResolver
		sutConfig config.RateLimit
		m         *mockResolver
		ctx       context.Context
		cancelFn  context.CancelFunc
	)

	BeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)
	})

	JustBeforeEach(func() {
		sut = NewRateLimitingResolver(ctx, sutConfig)
		m = &mockResolver{}
		m.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
		sut.Next(m)
	})

	Describe("Type", func() {
		It("follows conventions", func() {
			expectValidResolverType(sut)
		})
	})

	Describe("LogConfig", func() {
		BeforeEach(func() {
			sutConfig = config.RateLimit{Enable: true, Rate: 1, Burst: 1, IPv4Prefix: 32, IPv6Prefix: 64}
		})
		It("emits something", func() {
			logger, hook := log.NewMockLogger()
			sut.LogConfig(logger)
			Expect(hook.Records()).ShouldNot(BeEmpty())
		})
	})

	When("disabled", func() {
		BeforeEach(func() {
			sutConfig = config.RateLimit{Enable: false}
		})
		It("delegates every request to next", func() {
			req := newRequestWithClient("example.com.", A, "1.2.3.4")
			_, err := sut.Resolve(ctx, req)
			Expect(err).Should(Succeed())
			Expect(m.Calls).Should(HaveLen(1))
		})
		It("IsEnabled is false", func() {
			Expect(sut.IsEnabled()).Should(BeFalse())
		})
	})

	When("enabled with allowlist", func() {
		BeforeEach(func() {
			sutConfig = config.RateLimit{
				Enable: true, Rate: 1, Burst: 1,
				IPv4Prefix: 32, IPv6Prefix: 64,
				Allowlist: []string{"10.0.0.0/8"},
			}
			Expect(sutConfig.ValidateForTest()).Should(Succeed())
		})
		It("bypasses allowlisted clients regardless of bucket", func() {
			req := newRequestWithClient("example.com.", A, "10.1.2.3")
			for range 5 {
				_, err := sut.Resolve(ctx, req)
				Expect(err).Should(Succeed())
			}
		})
		It("bypasses requests with nil ClientIP", func() {
			req := newRequest("example.com.", A) // no client IP set
			for range 5 {
				_, err := sut.Resolve(ctx, req)
				Expect(err).Should(Succeed())
			}
		})
	})

	When("enabled with rate=1 burst=1", func() {
		var fakeNow time.Time
		BeforeEach(func() {
			fakeNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			sutConfig = config.RateLimit{
				Enable: true, Rate: 1, Burst: 1,
				IPv4Prefix: 32, IPv6Prefix: 64,
			}
			Expect(sutConfig.ValidateForTest()).Should(Succeed())
		})
		JustBeforeEach(func() {
			sut.clock = func() time.Time { return fakeNow }
		})

		It("allows first request, drops second", func() {
			req := newRequestWithClient("example.com.", A, "1.2.3.4")
			_, err := sut.Resolve(ctx, req)
			Expect(err).Should(Succeed())

			_, err = sut.Resolve(ctx, req)
			Expect(errors.Is(err, ErrRateLimited)).Should(BeTrue())
			Expect(m.Calls).Should(HaveLen(1)) // second never reached next
		})

		It("limits scoped IPv6 HTTP clients using their connection address", func() {
			req := newRequest("example.com.", A)
			req.ClientIP = util.HTTPClientIP(&http.Request{RemoteAddr: "[fe80::1%eth0]:12345"})
			_, err := sut.Resolve(ctx, req)
			Expect(err).Should(Succeed())
			req.ClientIP = util.HTTPClientIP(&http.Request{RemoteAddr: "[fe80::1%eth1]:54321"})
			_, err = sut.Resolve(ctx, req)
			Expect(err).Should(MatchError(ErrRateLimited))
			Expect(m.Calls).Should(HaveLen(1))
		})

		It("allows again after enough time has elapsed", func() {
			req := newRequestWithClient("example.com.", A, "1.2.3.4")
			_, _ = sut.Resolve(ctx, req)
			fakeNow = fakeNow.Add(2 * time.Second)
			_, err := sut.Resolve(ctx, req)
			Expect(err).Should(Succeed())
		})

		It("uses separate buckets for different /32s", func() {
			r1 := newRequestWithClient("example.com.", A, "1.2.3.4")
			r2 := newRequestWithClient("example.com.", A, "5.6.7.8")
			_, e1 := sut.Resolve(ctx, r1)
			_, e2 := sut.Resolve(ctx, r2)
			Expect(e1).Should(Succeed())
			Expect(e2).Should(Succeed())
		})

		It("drops every request while the bucket is exhausted", func() {
			req := newRequestWithClient("example.com.", A, "1.2.3.4")
			resp, err := sut.Resolve(ctx, req)
			Expect(err).Should(Succeed())
			Expect(resp).ShouldNot(BeNil())

			for range 2 {
				resp, err = sut.Resolve(ctx, req)
				Expect(err).Should(MatchError(ErrRateLimited))
				Expect(resp).Should(BeNil())
			}
			m.AssertNumberOfCalls(GinkgoT(), "Resolve", 1)
		})

		It("logs at most once per second per bucket", func() {
			req := newRequestWithClient("example.com.", A, "1.2.3.4")
			logger, hook := log.NewMockLogger()
			sut.logger = logger

			_, _ = sut.Resolve(ctx, req) // allowed
			_, _ = sut.Resolve(ctx, req) // drop, log #1
			_, _ = sut.Resolve(ctx, req) // drop in same second, no log
			Eventually(hook.Records).Should(HaveLen(1))

			fakeNow = fakeNow.Add(2 * time.Second)
			_, _ = sut.Resolve(ctx, req) // allowed (token refilled after 2 s)
			_, _ = sut.Resolve(ctx, req) // drop, log #2 (window expired)
			Eventually(hook.Records).Should(HaveLen(2))
		})

		It("tracks one bucket per client prefix", func() {
			Expect(sut.store.size.Load()).Should(BeZero())
			req := newRequestWithClient("example.com.", A, "1.2.3.4")
			_, err := sut.Resolve(ctx, req)
			Expect(err).Should(Succeed())
			Expect(sut.store.size.Load()).Should(BeNumerically("==", 1))

			_, err = sut.Resolve(ctx, req)
			Expect(err).Should(MatchError(ErrRateLimited))
			Expect(sut.store.size.Load()).Should(BeNumerically("==", 1))

			_, err = sut.Resolve(ctx, newRequestWithClient("example.com.", A, "5.6.7.8"))
			Expect(err).Should(Succeed())
			Expect(sut.store.size.Load()).Should(BeNumerically("==", 2))
		})

		It("aggregates IPv6 by /64 into one bucket", func() {
			r1 := newRequestWithClient("example.com.", A, "2001:db8::1")
			r2 := newRequestWithClient("example.com.", A, "2001:db8::ffff")
			_, e1 := sut.Resolve(ctx, r1)
			_, e2 := sut.Resolve(ctx, r2)
			Expect(e1).Should(Succeed())
			Expect(errors.Is(e2, ErrRateLimited)).Should(BeTrue())
		})

		It("normalises IPv4-mapped IPv6 to one bucket with IPv4", func() {
			r1 := newRequestWithClient("example.com.", A, "192.0.2.5")
			r2 := newRequestWithClient("example.com.", A, "::ffff:192.0.2.5")
			_, e1 := sut.Resolve(ctx, r1)
			_, e2 := sut.Resolve(ctx, r2)
			Expect(e1).Should(Succeed())
			Expect(errors.Is(e2, ErrRateLimited)).Should(BeTrue())
		})

		It("does not panic when a drop is logged for a malformed empty-question request", func() {
			req := &Request{
				ClientIP: net.ParseIP("1.2.3.4"),
				Req:      new(dns.Msg),
				Protocol: RequestProtocolUDP,
			}
			_, _ = sut.Resolve(ctx, req) // first allowed (or dropped — bucket=1/1 from prior tests; doesn't matter)
			Expect(func() { _, _ = sut.Resolve(ctx, req) }).ShouldNot(Panic())
		})
	})
})

type rateLimitStalledOutput struct {
	started chan struct{}
	release <-chan struct{}
	records chan string
	once    sync.Once
}

func (w *rateLimitStalledOutput) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	w.records <- string(p)

	return len(p), nil
}

func TestRateLimitingResolverDropsWithBlockedDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		out := &rateLimitStalledOutput{
			started: make(chan struct{}), release: release, records: make(chan string, 32),
		}
		r := NewRateLimitingResolver(ctx, config.RateLimit{
			Enable: true, Rate: 1, Burst: 1, IPv4Prefix: 32, IPv6Prefix: 64,
		})
		r.logger = slog.New(slog.NewTextHandler(out, nil))
		next := &mockResolver{}
		next.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
		r.Next(next)
		drop := func(req *Request) {
			t.Helper()
			_, err := r.Resolve(ctx, req)
			require.NoError(t, err)
			result := make(chan error, 1)
			go func() { _, err := r.Resolve(ctx, req); result <- err }()
			synctest.Wait()
			select {
			case err := <-result:
				require.ErrorIs(t, err, ErrRateLimited)
			default:
				t.Fatal("rate-limited request waited for diagnostic output")
			}
		}
		drop(newRequestWithClient("first.example.", A, "192.0.2.1"))
		select {
		case <-out.started:
		default:
			t.Fatal("drop diagnostic did not reach the output")
		}

		req := newRequestWithClient("before.example.", A, "192.0.2.2")
		drop(req)
		req.ClientIP[len(req.ClientIP)-1] = 99
		req.Req.Question[0].Name = "after.example."
		for i := range 16 {
			req := newRequestWithClient("overflow.example.", A, "192.0.2.3")
			req.ClientIP = net.IPv4(192, 0, 2, byte(i+3))
			drop(req)
		}
		unblock()
		synctest.Wait()
		require.Len(t, out.records, 2, "only the active diagnostic and one queued diagnostic may be retained")
		<-out.records
		select {
		case record := <-out.records:
			require.Contains(t, record, "192.0.2.2")
			require.NotContains(t, record, "192.0.2.99")
			require.Contains(t, record, "before.example.")
			require.NotContains(t, record, "after.example.")
		default:
			t.Fatal("queued diagnostic was not emitted")
		}
	})
}

func TestRateLimitingResolverDiagnosticsRetainRequestFields(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := NewRateLimitingResolver(ctx, config.RateLimit{
			Enable: true, Rate: 1, Burst: 1, IPv4Prefix: 32, IPv6Prefix: 64,
		})
		logger, hook := log.NewMockLogger()
		r.logger = logger
		next := &mockResolver{}
		next.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
		r.Next(next)
		ctx = log.CtxWithAttrs(ctx, slog.String("request_id", "MOCK_REQUEST_ID"))
		req := newRequestWithClient("example.com.", A, "192.0.2.1")
		_, err := r.Resolve(ctx, req)
		require.NoError(t, err)
		_, err = r.Resolve(ctx, req)
		require.ErrorIs(t, err, ErrRateLimited)
		synctest.Wait()
		records := hook.Records()
		require.Len(t, records, 1)
		fields := make(map[string]string)
		records[0].Attrs(func(attr slog.Attr) bool {
			fields[attr.Key] = attr.Value.String()

			return true
		})
		require.Equal(t, "MOCK_REQUEST_ID", fields["request_id"])
	})
}
