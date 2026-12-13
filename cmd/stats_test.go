package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func sampleSummary() statsSummary {
	return statsSummary{
		TotalQueries: 12431, CachedCount: 5102, ForwardedCount: 4445,
		BlockedCount: 2884, BlockedPercentage: 23.2, FilteredCount: 1620,
		LocalCount: 12, DroppedCount: 3, ErrorCount: 7,
		AvgResponseMs: 7, CacheHitRate: 0.41, CacheEntries: 8123,
	}
}

func sampleStats() *statsSnapshot {
	return &statsSnapshot{
		summary:   new(sampleSummary()),
		topDomain: []nameCount{{Name: "github.com", Count: 1203}},
		topBlkDom: []nameCount{{Name: "ads.example.com", Count: 402}},
		topClient: []clientCount{{Name: "10.0.0.5", Count: 4310, Blocked: 1204}},
		queryType: []queryTypeCount{
			{Type: "A", Count: 9000, Percentage: 72.4},
			{Type: "AAAA", Count: 3431, Percentage: 27.6},
		},
		lists: &statsLists{DenylistGroups: 2, ListedDomains: 147000, AllowlistDomains: 30},
		days:  7,
	}
}

var _ = Describe("renderStats", func() {
	DescribeTable("shows server calendar windows without guessing dates", func(days int, want string) {
		snapshot := sampleStats()
		snapshot.days = days
		var buf bytes.Buffer
		renderStats(&buf, snapshot)
		out := buf.String()
		header, _, _ := strings.Cut(out, "\n")

		Expect(out).Should(HavePrefix(want + "\n\n"))
		Expect(header).ShouldNot(ContainSubstring("UTC"))
		Expect(header).ShouldNot(MatchRegexp(`\d{4}-\d{2}-\d{2}`))
	},
		Entry("seven days", 7,
			"Window: last 7 calendar day(s), including today (server time) - top lists and query types"),
		Entry("thirty days", 30,
			"Window: last 30 calendar day(s), including today (server time) - top lists and query types"),
	)

	It("renders a populated snapshot with formatted numbers and all sections", func() {
		var buf bytes.Buffer

		renderStats(&buf, sampleStats())
		out := buf.String()

		Expect(out).Should(ContainSubstring("Window:"))
		Expect(out).Should(ContainSubstring("(server time)"))
		Expect(out).Should(ContainSubstring("last 7 calendar day(s), including today"))
		Expect(out).Should(ContainSubstring("Summary (all time)"))
		Expect(out).Should(ContainSubstring("Queries"))
		Expect(out).Should(ContainSubstring("12,431")) // thousands separator
		Expect(out).Should(ContainSubstring("41.0%"))  // cache hit rate 0.41 -> 41.0%
		Expect(out).Should(ContainSubstring("Top Domains"))
		Expect(out).Should(ContainSubstring("github.com"))
		Expect(out).Should(ContainSubstring("Top Blocked"))
		Expect(out).Should(ContainSubstring("ads.example.com"))
		// blocked and filtered are separate rows, each with its own share of queries
		Expect(out).Should(ContainSubstring("Blocked"))
		Expect(out).Should(ContainSubstring("2,884 (23.2%)"))
		Expect(out).Should(ContainSubstring("Filtered"))
		Expect(out).Should(ContainSubstring("1,620 (13.0%)"))
		Expect(out).Should(ContainSubstring("Top Clients"))
		Expect(out).Should(ContainSubstring("10.0.0.5"))
		Expect(out).Should(ContainSubstring("1,204"))
		Expect(out).Should(ContainSubstring("By Query Type"))
		Expect(out).Should(ContainSubstring("Cache: 8,123 entries"))
		Expect(out).Should(ContainSubstring("Lists"))
		Expect(out).Should(ContainSubstring("7 ms"))
		Expect(out).Should(ContainSubstring("147,000"))
		// higher count sorts first
		Expect(strings.Index(out, "9,000")).Should(BeNumerically("<", strings.Index(out, "3,431")))
	})

	It("renders (none) for empty lists and avoids divide-by-zero when there are no queries", func() {
		s := &statsSnapshot{
			summary: &statsSummary{}, // all zero
			days:    7,
		}
		var buf bytes.Buffer

		renderStats(&buf, s)
		out := buf.String()

		Expect(out).Should(ContainSubstring("Top Domains: (none)"))
		Expect(out).Should(ContainSubstring("Top Blocked: (none)"))
		Expect(out).Should(ContainSubstring("Top Clients: (none)"))
		Expect(out).Should(ContainSubstring("By Query Type: (none)"))
		Expect(out).Should(ContainSubstring("Lists: (none)"))
		Expect(out).Should(ContainSubstring("0.0%")) // no panic, graceful percentage
	})

	It("formats integers with thousands separators", func() {
		Expect(formatInt(0)).Should(Equal("0"))
		Expect(formatInt(999)).Should(Equal("999"))
		Expect(formatInt(12431)).Should(Equal("12,431"))
		Expect(formatInt(1000000)).Should(Equal("1,000,000"))
		Expect(formatInt(-12431)).Should(Equal("-12,431"))
	})

	It("formats unsigned counters with thousands separators", func() {
		Expect(formatCount(0)).Should(Equal("0"))
		Expect(formatCount(12431)).Should(Equal("12,431"))
		Expect(formatCount(1000000)).Should(Equal("1,000,000"))
		Expect(formatCount(^uint64(0))).Should(Equal("18,446,744,073,709,551,615"))
	})

	It("formats percentages and guards against zero totals", func() {
		Expect(formatPercent(41, 100)).Should(Equal("41.0%"))
		Expect(formatPercent(0, 0)).Should(Equal("0.0%"))
	})
})

var _ = Describe("stats command", func() {
	var (
		ts      *httptest.Server
		handler func(w http.ResponseWriter, _ *http.Request)
	)

	JustBeforeEach(func() {
		ts = testHTTPAPIServer(handler)
	})
	JustAfterEach(func() {
		ts.Close()
	})

	It("documents the supported day windows", func() {
		Expect(newStatsCommand().Flags().Lookup("days").Usage).Should(ContainSubstring("7 or 30"))
	})

	When("the requested window or limit is unsupported", func() {
		var requests atomic.Int32

		BeforeEach(func() {
			requests.Store(0)
			handler = func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})

		It("rejects limits outside the server ranking range before requesting statistics", func() {
			for _, limit := range []string{"-1", "0", "51"} {
				cmd := withContext(newStatsCommand())
				Expect(cmd.Flags().Set("limit", limit)).Should(Succeed())
				Expect(stats(cmd, nil)).Should(MatchError("--limit must be between 1 and 50"))
			}
			Expect(requests.Load()).Should(BeZero())
		})

		DescribeTable("rejects the window before making API requests", func(days string) {
			cmd := withContext(newStatsCommand())
			var buf bytes.Buffer
			cmd.SetOut(&buf)
			Expect(cmd.Flags().Set("days", days)).Should(Succeed())

			Expect(stats(cmd, []string{})).Should(MatchError("--days must be 7 or 30"))
			Expect(requests.Load()).Should(BeZero())
			Expect(buf.String()).Should(BeEmpty())
		},
			Entry("negative", "-1"),
			Entry("all time", "0"),
			Entry("one day", "1"),
			Entry("two days", "2"),
			Entry("six days", "6"),
			Entry("fourteen days", "14"),
			Entry("twenty-nine days", "29"),
			Entry("thirty-one days", "31"),
			Entry("ninety days", "90"),
		)
	})

	When("stats are available", func() {
		BeforeEach(func() {
			handler = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")

				switch {
				case strings.HasPrefix(r.URL.Path, "/api/stats/summary"):
					writeTestJSON(w, sampleSummary())
				case r.URL.Path == "/api/stats/top_domains" && r.URL.Query().Get("blocked") == "true":
					writeTestJSON(w, []nameCount{{Name: "ads.example.com", Count: 402}})
				case r.URL.Path == "/api/stats/top_domains":
					writeTestJSON(w, []nameCount{{Name: "github.com", Count: 1203}})
				case r.URL.Path == "/api/stats/top_clients":
					writeTestJSON(w, []clientCount{{Name: "10.0.0.5", Count: 4310, Blocked: 1204}})
				case r.URL.Path == "/api/stats/query_types":
					writeTestJSON(w, []queryTypeCount{{Type: "A", Count: 9000, Percentage: 72.4}})
				case r.URL.Path == "/api/stats/lists":
					writeTestJSON(w, statsLists{DenylistGroups: 1, ListedDomains: 142000, AllowlistDomains: 30})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}
		})

		It("renders the dashboard to the command output", func() {
			cmd := withContext(newStatsCommand())
			var buf bytes.Buffer
			cmd.SetOut(&buf)

			Expect(stats(cmd, []string{})).Should(Succeed())
			Expect(buf.String()).Should(ContainSubstring("Queries"))
			Expect(buf.String()).Should(ContainSubstring("github.com"))
			Expect(buf.String()).Should(ContainSubstring("Cache:"))
			Expect(buf.String()).Should(ContainSubstring("142,000"))
		})
	})

	When("the days and limit flags are set", func() {
		var seen string

		BeforeEach(func() {
			handler = func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/stats/top_domains" && r.URL.Query().Get("blocked") == "" {
					seen = r.URL.RawQuery
				}

				w.Header().Set("Content-Type", "application/json")

				switch {
				case strings.HasPrefix(r.URL.Path, "/api/stats/summary"):
					writeTestJSON(w, sampleSummary())
				case r.URL.Path == "/api/stats/top_domains",
					r.URL.Path == "/api/stats/top_clients",
					r.URL.Path == "/api/stats/query_types":
					writeTestJSON(w, []nameCount{})
				case r.URL.Path == "/api/stats/lists":
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}
		})

		DescribeTable("passes them to the API and tolerates disabled lists", func(days string) {
			cmd := withContext(newStatsCommand())
			var buf bytes.Buffer
			cmd.SetOut(&buf)
			Expect(cmd.Flags().Set("days", days)).Should(Succeed())
			Expect(cmd.Flags().Set("limit", "5")).Should(Succeed())

			Expect(stats(cmd, []string{})).Should(Succeed())
			Expect(seen).Should(ContainSubstring("days=" + days))
			Expect(seen).Should(ContainSubstring("limit=5"))
			// a disabled lists endpoint must not fail the command
			Expect(buf.String()).Should(ContainSubstring("Lists: (none)"))
		},
			Entry("seven days", "7"),
			Entry("thirty days", "30"),
		)
	})

	When("ranking counters exceed 32 bits", func() {
		BeforeEach(func() {
			handler = func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/stats/summary":
					writeTestJSON(w, sampleSummary())
				case "/api/stats/top_domains":
					_, _ = io.WriteString(w, `[{"name":"large.example","count":4294967296}]`)
				case "/api/stats/top_clients":
					_, _ = io.WriteString(w, `[{"name":"MOCK_CLIENT","count":4294967297,"blocked":4294967296}]`)
				case "/api/stats/query_types":
					_, _ = io.WriteString(w, `[]`)
				default:
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}
		})
		It("decodes and renders the complete backend counters", func() {
			cmd := withContext(newStatsCommand())
			var buf bytes.Buffer
			cmd.SetOut(&buf)
			Expect(stats(cmd, nil)).Should(Succeed())
			Expect(buf.String()).Should(ContainSubstring("4,294,967,296"))
			Expect(buf.String()).Should(ContainSubstring("4,294,967,297"))
		})
	})

	When("statistics are disabled (503)", func() {
		BeforeEach(func() {
			handler = func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})
		It("returns a friendly error", func() {
			err := stats(withContext(newStatsCommand()), []string{})
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("disabled"))
		})
	})

	When("server returns 500", func() {
		BeforeEach(func() {
			handler = func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		It("returns an error", func() {
			err := stats(withContext(newStatsCommand()), []string{})
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("500 Internal Server Error"))
		})
	})

	When("the API URL is unreachable", func() {
		It("returns a transport error", func() {
			apiPort = 0
			err := stats(withContext(newStatsCommand()), []string{})
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("connection refused"))
		})
	})
})

func writeTestJSON(w http.ResponseWriter, v any) {
	data, err := json.Marshal(v)
	Expect(err).Should(Succeed())
	_, err = w.Write(data)
	Expect(err).Should(Succeed())
}
