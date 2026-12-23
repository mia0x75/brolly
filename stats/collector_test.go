package stats

import (
	"math"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Collector", func() {
	var sut *Collector

	BeforeEach(func() {
		sut = NewCollector()
	})

	answered := func(rtype, qtype, rcode, domain, client string) Sample {
		return Sample{
			Disposition: DispositionAnswered,
			RType:       rtype, QType: qtype, RCode: rcode,
			Domain: domain, Client: client, DurationMs: 10,
		}
	}

	Describe("summary", func() {
		It("keeps accumulated counts beyond the 32-bit limit", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T10:00:00Z")}
			c := newCollectorWithClock(clk.now)
			b := c.currentBucket(clk.now())
			rtypes := []string{"CACHED", "RESOLVED", "BLOCKED", "FILTERED", "HOSTSFILE", "BOGUS"}
			for _, rtype := range rtypes {
				c.lifetime.byResponseType[rtype] = math.MaxInt32
				b.byResponseType[rtype] = math.MaxInt32
			}
			c.lifetime.dropped, c.lifetime.errs = math.MaxInt32, math.MaxInt32
			b.dropped, b.errors = math.MaxInt32, math.MaxInt32
			c.lifetime.durationSumMs = 5 * int64(math.MaxInt32) * 10
			b.durationSumMs = c.lifetime.durationSumMs
			b.byQueryType["A"], b.byResponseCode["NOERROR"] = math.MaxInt32, math.MaxInt32
			b.domains["example.com"], b.blockedDomains["example.com"] = math.MaxInt32, math.MaxInt32
			b.clients["client"] = math.MaxInt32
			for _, rtype := range rtypes {
				c.Record(answered(rtype, "A", "NOERROR", "example.com", "client"))
			}
			c.Record(Sample{Disposition: DispositionDropped})
			c.Record(Sample{Disposition: DispositionErrored})

			res := c.Snapshot()
			count := int64(math.MaxInt32) + 1
			Expect(res.Summary.Queries).Should(Equal(8 * count))
			Expect(res.Summary.Cached).Should(Equal(count))
			Expect(res.Summary.Forwarded).Should(Equal(count))
			Expect(res.Summary.Blocked).Should(Equal(count))
			Expect(res.Summary.Filtered).Should(Equal(count))
			Expect(res.Summary.Local).Should(Equal(count))
			Expect(res.Summary.Dropped).Should(Equal(count))
			Expect(res.Summary.Errors).Should(Equal(2 * count))
			Expect(res.Summary.AvgResponseMs).Should(Equal(10))
			Expect(res.Summary.CacheHitRate).Should(Equal(0.5))
			Expect(res.PerHour[0].Queries).Should(Equal(8 * count))
			Expect(res.PerHour[0].Blocked).Should(Equal(count))
			Expect(res.PerHour[0].Filtered).Should(Equal(count))
			Expect(res.ByQueryType["A"]).Should(Equal(count + 5))
			Expect(res.ByResponseCode["NOERROR"]).Should(Equal(count + 5))
			Expect(res.TopDomains[0].Count).Should(Equal(count + 5))
			Expect(res.TopClients[0].Count).Should(Equal(count + 5))

			clk.t = clk.t.Add(time.Hour)
			c.Record(answered("BLOCKED", "A", "NOERROR", "example.com", "client"))
			res = c.Snapshot()
			Expect(res.Summary.Queries).Should(Equal(8*count + 1))
			Expect(res.ByResponseType["BLOCKED"]).Should(Equal(count + 1))
			Expect(res.ByQueryType["A"]).Should(Equal(count + 6))
			Expect(res.ByResponseCode["NOERROR"]).Should(Equal(count + 6))
			Expect(res.TopDomains[0].Count).Should(Equal(count + 6))
			Expect(res.TopBlockedDomains[0].Count).Should(Equal(count + 1))
			Expect(res.TopClients[0].Count).Should(Equal(count + 6))
		})

		DescribeTable("excludes failures from average latency without losing counts",
			func(success bool) {
				if success {
					sut.Record(answered("RESOLVED", "A", "NOERROR", "success.example", "client"))
				}
				failure := answered("BOGUS", "A", "SERVFAIL", "failure.example", "client")
				failure.DurationMs = 100
				sut.Record(failure)
				sut.Record(Sample{Disposition: DispositionErrored, DurationMs: 200})
				sut.Record(Sample{Disposition: DispositionDropped, DurationMs: 300})
				res := sut.Snapshot()
				wantTotal, wantAverage := int64(3), 0
				if success {
					wantTotal, wantAverage = 4, 10
				}
				Expect(res.Summary.Queries).Should(Equal(wantTotal))
				Expect(res.Summary.Errors).Should(Equal(int64(2)))
				Expect(res.Summary.Dropped).Should(Equal(int64(1)))
				Expect(res.Summary.AvgResponseMs).Should(Equal(wantAverage))
				Expect(res.ByResponseType["BOGUS"]).Should(Equal(int64(1)))
				Expect(res.ByResponseCode["SERVFAIL"]).Should(Equal(int64(1)))
			},
			Entry("mixed success and failures", true),
			Entry("only failures", false),
		)

		It("classifies response types into curated categories", func() {
			sut.Record(answered("CACHED", "A", "NOERROR", "a.com", "c1"))
			sut.Record(answered("RESOLVED", "A", "NOERROR", "b.com", "c1"))
			sut.Record(answered("CONDITIONAL", "A", "NOERROR", "c.com", "c2"))
			sut.Record(answered("BLOCKED", "A", "NOERROR", "ads.com", "c2"))
			sut.Record(answered("FILTERED", "AAAA", "NOERROR", "d.com", "c2"))
			sut.Record(answered("NOTFQDN", "A", "NOERROR", "notfqdn.local", "c2"))
			sut.Record(answered("HOSTSFILE", "A", "NOERROR", "e.com", "c1"))
			sut.Record(Sample{Disposition: DispositionDropped, QType: "A", Domain: "x.com", Client: "c3", DurationMs: 1})
			sut.Record(Sample{Disposition: DispositionErrored, QType: "A", DurationMs: 2})

			res := sut.Snapshot()

			Expect(res.Summary.Cached).Should(Equal(int64(1)))
			Expect(res.Summary.Forwarded).Should(Equal(int64(2))) // RESOLVED + CONDITIONAL
			Expect(res.Summary.Blocked).Should(Equal(int64(1)))   // BLOCKED only
			Expect(res.Summary.Filtered).Should(Equal(int64(2)))  // FILTERED + NOTFQDN
			Expect(res.Summary.Local).Should(Equal(int64(1)))     // HOSTSFILE
			Expect(res.Summary.Dropped).Should(Equal(int64(1)))
			Expect(res.Summary.Errors).Should(Equal(int64(1)))
			Expect(res.Summary.Queries).Should(Equal(int64(9)))
			// 7 answered queries × 10ms each / 7; drop (1ms) and error (2ms) latency is excluded.
			Expect(res.Summary.AvgResponseMs).Should(Equal(10))
		})

		It("counts only true blocks in Top Blocked, not query-type filtered responses", func() {
			sut.Record(answered("BLOCKED", "A", "NOERROR", "ads.com", "c1"))
			sut.Record(answered("FILTERED", "AAAA", "NOERROR", "example.com", "c1"))
			sut.Record(answered("NOTFQDN", "A", "NOERROR", "notfqdn.local", "c1"))

			names := namesOf(sut.Snapshot().TopBlockedDomains)
			Expect(names).Should(ContainElement("ads.com"))
			Expect(names).ShouldNot(ContainElement("example.com"))
			Expect(names).ShouldNot(ContainElement("notfqdn.local"))
		})

		It("counts rebinding-protection hits as blocked, not filtered", func() {
			sut.Record(answered("BLOCKED", "A", "NOERROR", "ads.com", "c1"))
			sut.Record(answered("REBIND", "A", "NOERROR", "rebind.example.com", "c1"))
			sut.Record(answered("FILTERED", "AAAA", "NOERROR", "example.com", "c1"))

			res := sut.Snapshot()

			Expect(res.Summary.Blocked).Should(Equal(int64(2)))  // BLOCKED + REBIND
			Expect(res.Summary.Filtered).Should(Equal(int64(1))) // FILTERED only
			Expect(namesOf(res.TopBlockedDomains)).Should(ContainElement("rebind.example.com"))
		})

		It("counts DNSSEC validation failures as errors, not blocked", func() {
			sut.Record(answered("BLOCKED", "A", "NOERROR", "ads.com", "c1"))
			sut.Record(answered("BOGUS", "A", "SERVFAIL", "bogus.example.com", "c1"))
			sut.Record(Sample{Disposition: DispositionErrored, QType: "A", DurationMs: 2})

			res := sut.Snapshot()

			Expect(res.Summary.Blocked).Should(Equal(int64(1))) // BLOCKED only
			Expect(res.Summary.Errors).Should(Equal(int64(2)))  // chain error + BOGUS
			// a domain with broken signatures is not something brolly blocked
			Expect(namesOf(res.TopBlockedDomains)).ShouldNot(ContainElement("bogus.example.com"))
			// still a query that reached an answer, so it counts in the total
			Expect(res.Summary.Queries).Should(Equal(int64(3)))
		})

		It("computes cacheHitRate as cached/(cached+forwarded)", func() {
			sut.Record(answered("CACHED", "A", "NOERROR", "a.com", "c1"))
			sut.Record(answered("CACHED", "A", "NOERROR", "a.com", "c1"))
			sut.Record(answered("RESOLVED", "A", "NOERROR", "b.com", "c1"))

			Expect(sut.Snapshot().Summary.CacheHitRate).Should(BeNumerically("~", 0.666, 0.01))
		})

		It("returns zero cacheHitRate when there are no cache lookups", func() {
			sut.Record(answered("BLOCKED", "A", "NOERROR", "ads.com", "c1"))

			Expect(sut.Snapshot().Summary.CacheHitRate).Should(Equal(0.0))
		})

		It("orders equal-count top entries alphabetically", func() {
			sut.Record(answered("RESOLVED", "A", "NOERROR", "bbb.com", "c1"))
			sut.Record(answered("RESOLVED", "A", "NOERROR", "aaa.com", "c1"))

			top := sut.Snapshot().TopDomains
			Expect(top).Should(HaveLen(2))
			Expect(top[0].Name).Should(Equal("aaa.com"))
			Expect(top[1].Name).Should(Equal("bbb.com"))
		})

		It("exposes raw byResponseType / byQueryType / byResponseCode", func() {
			sut.Record(answered("CACHED", "A", "NOERROR", "a.com", "c1"))
			sut.Record(answered("BLOCKED", "AAAA", "NXDOMAIN", "ads.com", "c1"))

			res := sut.Snapshot()
			Expect(res.ByResponseType).Should(HaveKeyWithValue("CACHED", int64(1)))
			Expect(res.ByResponseType).Should(HaveKeyWithValue("BLOCKED", int64(1)))
			Expect(res.ByQueryType).Should(HaveKeyWithValue("A", int64(1)))
			Expect(res.ByQueryType).Should(HaveKeyWithValue("AAAA", int64(1)))
			Expect(res.ByResponseCode).Should(HaveKeyWithValue("NOERROR", int64(1)))
			Expect(res.ByResponseCode).Should(HaveKeyWithValue("NXDOMAIN", int64(1)))
		})
	})

	Describe("windowing", func() {
		It("excludes future hours after a clock correction", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T10:30:00Z")}
			c := newCollectorWithClock(clk.now)
			c.Record(answered("CACHED", "A", "NOERROR", "future.test", "client"))
			clk.t = clk.t.Add(-2 * time.Hour)
			res := c.Snapshot()
			Expect(res.PerHour).To(BeEmpty())
			Expect(res.Start).To(BeTemporally("<=", res.End))
			c.Record(answered("RESOLVED", "A", "NOERROR", "current.test", "client"))
			Expect(c.buckets).To(HaveLen(1))
			res = c.Snapshot()
			Expect(res.Summary.Queries).To(Equal(int64(2)))
			Expect(namesOf(res.TopDomains)).To(ConsistOf("current.test"))
			corrected := clk.t
			Expect(res.Start).To(BeTemporally("==", corrected))
			clk.t = clk.t.Add(2*time.Hour + time.Minute)
			res = c.Snapshot()
			Expect(res.PerHour).To(HaveLen(1))
			Expect(res.Start).To(BeTemporally("==", corrected))
		})

		It("evicts buckets older than 24h but keeps the all-time summary", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T00:30:00Z")}
			c := newCollectorWithClock(clk.now)

			c.Record(Sample{Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A", Domain: "old.com"})

			clk.t = mustParse("2026-06-09T01:30:00Z") // > 24h later
			c.Record(Sample{Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A", Domain: "new.com"})

			res := c.Snapshot()
			// The window only sees the newer sample ...
			Expect(res.ByResponseType).Should(HaveKeyWithValue("RESOLVED", int64(1)))
			names := namesOf(res.TopDomains)
			Expect(names).Should(ContainElement("new.com"))
			Expect(names).ShouldNot(ContainElement("old.com"))
			// ... but the summary is all-time cumulative and never shrinks.
			Expect(res.Summary.Queries).Should(Equal(int64(2)))
		})

		It("keeps the summary monotonic across window evictions", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T00:30:00Z")}
			c := newCollectorWithClock(clk.now)

			c.Record(Sample{Disposition: DispositionAnswered, RType: "CACHED", QType: "A", Domain: "a.com"})

			first := c.Snapshot().Summary
			Expect(first.Queries).Should(Equal(int64(1)))

			clk.t = mustParse("2026-06-09T01:30:00Z") // > 24h later, old bucket evicted
			c.Record(Sample{Disposition: DispositionAnswered, RType: "BLOCKED", QType: "A", Domain: "ads.com"})

			second := c.Snapshot().Summary
			Expect(second.Queries).Should(Equal(int64(2)))
			Expect(second.Blocked).Should(Equal(int64(1)))
			Expect(first.Queries).Should(BeNumerically(">=", 1))
			Expect(second.Queries).Should(BeNumerically(">=", first.Queries))
		})

		It("builds a per-hour series across buckets", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T10:00:00Z")}
			c := newCollectorWithClock(clk.now)

			c.Record(Sample{Disposition: DispositionAnswered, RType: "BLOCKED", QType: "A", Domain: "ads.com"})
			clk.t = mustParse("2026-06-08T11:00:00Z")
			c.Record(Sample{Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A", Domain: "ok.com"})

			res := c.Snapshot()
			Expect(res.PerHour).Should(HaveLen(2))

			var total, blocked int64
			for _, p := range res.PerHour {
				total += p.Queries
				blocked += p.Blocked
			}
			Expect(total).Should(Equal(int64(2)))
			Expect(blocked).Should(Equal(int64(1)))
		})

		It("counts cache hits in their own hourly buckets", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T10:00:00Z")}
			c := newCollectorWithClock(clk.now)
			c.Record(Sample{Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A", Domain: "ok.example"})
			c.Record(Sample{Disposition: DispositionAnswered, RType: "CACHED", QType: "A", Domain: "ok.example"})
			c.Record(Sample{Disposition: DispositionAnswered, RType: "CACHED", QType: "AAAA", Domain: "ok.example"})
			clk.t = mustParse("2026-06-08T11:00:00Z")
			c.Record(Sample{Disposition: DispositionAnswered, RType: "CACHED", QType: "A", Domain: "ok.example"})
			clk.t = mustParse("2026-06-08T12:00:00Z")
			c.Record(Sample{Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A", Domain: "ok.example"})

			res := c.Snapshot()
			Expect(res.PerHour).Should(HaveLen(3))
			Expect(res.PerHour[0].Cached).Should(Equal(int64(2)))
			Expect(res.PerHour[1].Cached).Should(Equal(int64(1)))
			Expect(res.PerHour[2].Cached).Should(BeZero())
			Expect(res.Summary.Cached).Should(Equal(int64(3)))
		})

		It("counts only true blocks in the per-hour blocked series", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T10:00:00Z")}
			c := newCollectorWithClock(clk.now)

			c.Record(Sample{Disposition: DispositionAnswered, RType: "BLOCKED", QType: "A", Domain: "ads.com"})
			c.Record(Sample{Disposition: DispositionAnswered, RType: "REBIND", QType: "A", Domain: "rebind.com"})
			c.Record(Sample{Disposition: DispositionAnswered, RType: "FILTERED", QType: "AAAA", Domain: "ok.com"})
			c.Record(Sample{Disposition: DispositionAnswered, RType: "NOTFQDN", QType: "A", Domain: "notfqdn"})

			res := c.Snapshot()

			Expect(res.PerHour).Should(HaveLen(1))
			Expect(res.PerHour[0].Queries).Should(Equal(int64(4)))
			// BLOCKED + REBIND; query-type filtered and NOTFQDN are not blocks.
			Expect(res.PerHour[0].Blocked).Should(Equal(int64(2)))
			// FILTERED + NOTFQDN keep their own series, so the volume the blocked
			// series no longer carries stays observable per hour.
			Expect(res.PerHour[0].Filtered).Should(Equal(int64(2)))
		})

		It("prunes high-cardinality maps of closed buckets to keepPerHour", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T10:00:00Z")}
			c := newCollectorWithClock(clk.now)

			for i := range keepPerHour + 50 {
				c.Record(Sample{
					Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A",
					Domain: domainN(i), Client: "c1",
				})
			}
			// Roll to next hour: the previous bucket becomes closed and is pruned.
			clk.t = mustParse("2026-06-08T11:00:00Z")
			c.Record(Sample{Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A", Domain: "trigger.com"})

			c.mu.RLock()
			defer c.mu.RUnlock()
			closed := c.buckets["2026060810"]
			Expect(closed.domains).Should(HaveLen(keepPerHour))
		})

		It("caps the current bucket working set", func() {
			clk := &fakeClock{t: mustParse("2026-06-08T10:00:00Z")}
			c := newCollectorWithClock(clk.now)

			for i := range maxTrackedPerHour + 10 {
				c.Record(Sample{
					Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A",
					Domain: domainN(i),
				})
			}

			c.mu.RLock()
			defer c.mu.RUnlock()
			cur := c.buckets["2026060810"]
			Expect(len(cur.domains)).Should(BeNumerically("<=", maxTrackedPerHour))
		})
	})

	Describe("point-in-time gauges", func() {
		It("tracks the latest cache entry count", func() {
			sut.SetCacheEntries(42)
			sut.SetCacheEntries(99)
			Expect(sut.Snapshot().CacheEntries).Should(Equal(99))
		})

		It("keeps absent lists writable and snapshots independent", func() {
			sut.SetListCounts(nil, nil)
			lists := sut.Snapshot().Lists
			Expect(lists.Denylist).To(Equal(map[string]int{}))
			Expect(lists.Allowlist).To(Equal(map[string]int{}))
			sut.SetDenylistCount("ads", 1)
			sut.SetAllowlistCount("home", 2)
			Expect(lists.Denylist).To(BeEmpty())
			Expect(lists.Allowlist).To(BeEmpty())
			current := sut.Snapshot().Lists
			Expect(current.Denylist).To(HaveKeyWithValue("ads", 1))
			Expect(current.Allowlist).To(HaveKeyWithValue("home", 2))
		})

		It("tracks per-group denylist and allowlist counts", func() {
			sut.SetDenylistCount("ads", 52000)
			sut.SetAllowlistCount("white", 12)

			res := sut.Snapshot()
			Expect(res.Lists.Denylist).Should(HaveKeyWithValue("ads", 52000))
			Expect(res.Lists.Allowlist).Should(HaveKeyWithValue("white", 12))
		})
	})

	Describe("timestamp normalization", func() {
		It("reports start, end and per-hour timestamps in UTC regardless of the clock's zone", func() {
			ist := time.FixedZone("IST", 5*3600+1800) // +05:30, a sub-hour offset
			clk := &fakeClock{t: mustParse("2026-06-08T10:15:00Z").In(ist)}
			c := newCollectorWithClock(clk.now)

			c.Record(Sample{Disposition: DispositionAnswered, RType: "RESOLVED", QType: "A", Domain: "x.com"})

			res := c.Snapshot()
			Expect(res.Start.Location()).Should(Equal(time.UTC))
			Expect(res.End.Location()).Should(Equal(time.UTC))
			Expect(res.PerHour).Should(HaveLen(1))
			Expect(res.PerHour[0].Hour.Location()).Should(Equal(time.UTC))
			// 10:15Z truncates to the 10:00Z hour, not a 10:30 sub-hour boundary.
			Expect(res.PerHour[0].Hour).Should(BeTemporally("==", mustParse("2026-06-08T10:00:00Z")))
		})
	})
})

type fakeClock struct{ t time.Time }

func (f *fakeClock) now() time.Time { return f.t }

func mustParse(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	Expect(err).Should(Succeed())

	return t
}

func namesOf(in []NameCount) []string {
	out := make([]string, 0, len(in))
	for _, nc := range in {
		out = append(out, nc.Name)
	}

	return out
}

func domainN(i int) string {
	return "d" + strconv.Itoa(i) + ".com"
}
