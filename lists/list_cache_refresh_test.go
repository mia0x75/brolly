package lists

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/mia0x75/brolly/config"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
)

type refreshTestDownloader func(context.Context, string) (io.ReadCloser, error)

func (d refreshTestDownloader) DownloadFile(ctx context.Context, source string) (io.ReadCloser, error) {
	return d(ctx, source)
}

type cancelListReader struct {
	io.Reader

	cancel context.CancelFunc
}

type failingListReader struct {
	io.Reader

	readErr   error
	cancel    context.CancelFunc
	committed bool
}

func (r *failingListReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF && r.cancel != nil {
		r.cancel()

		return n, io.EOF
	}
	if err == io.EOF && r.readErr != nil {
		return n, r.readErr
	}

	return n, err
}

func (r *failingListReader) Close() error { return nil }

func (r *failingListReader) Commit() error {
	r.committed = true

	return nil
}

func (r cancelListReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()

	return n, err
}

func TestListParseCancellationWithFullBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		downloader := refreshTestDownloader(func(context.Context, string) (io.ReadCloser, error) {
			return io.NopCloser(cancelListReader{Reader: strings.NewReader("new.example\n"), cancel: cancel}), nil
		})
		opener, err := NewSourceOpener("test", config.BytesSource{
			Type: config.BytesSourceTypeHttp, From: "https://lists.example/denylist",
		}, downloader)
		require.NoError(t, err)
		entries := make(chan listEntry, sourceEntriesBufferCap)
		for range cap(entries) {
			entries <- listEntry{host: "buffered.example"}
		}
		done := make(chan error, 1)
		cache := &ListCache{}
		go func() { done <- cache.parseFile(ctx, opener, 0, entries) }()
		synctest.Wait()
		select {
		case err = <-done:
		default:
			<-entries
			err = <-done
			t.Error("canceled list producer remained blocked on a full buffer without a consumer")
		}
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestListRefreshAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		downloader := refreshTestDownloader(func(context.Context, string) (io.ReadCloser, error) {
			calls++
			if calls == 2 {
				return io.NopCloser(cancelListReader{Reader: strings.NewReader("discarded.example\n"), cancel: cancel}), nil
			}

			return io.NopCloser(strings.NewReader(fmt.Sprintf("version%d.example\n", calls))), nil
		})
		cfg := config.SourceLoading{Strategy: config.InitStrategyFailOnError, RefreshPeriod: -1}
		cache, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg,
			map[string][]config.BytesSource{"ads": config.NewBytesSources("https://lists.example/denylist")}, downloader)
		require.NoError(t, err)
		require.ErrorIs(t, cache.Refresh(ctx), context.Canceled)
		require.NotEmpty(t, cache.Match("version1.example", []string{"ads"}))
		require.Empty(t, cache.Match("discarded.example", []string{"ads"}))
		require.NoError(t, cache.Refresh(t.Context()))
		require.NotEmpty(t, cache.Match("version3.example", []string{"ads"}))
		require.Empty(t, cache.Match("version1.example", []string{"ads"}))
	})
}

func TestListRefreshCancellationAtEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var refreshing bool
	partial := &failingListReader{Reader: strings.NewReader("discarded.example\n"), cancel: cancel}
	downloader := refreshTestDownloader(func(context.Context, string) (io.ReadCloser, error) {
		if refreshing {
			return partial, nil
		}

		return io.NopCloser(strings.NewReader("old.example\n")), nil
	})
	cfg := config.SourceLoading{Strategy: config.InitStrategyFailOnError, RefreshPeriod: -1}
	cache, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg,
		map[string][]config.BytesSource{"ads": config.NewBytesSources("https://lists.example/denylist")}, downloader)
	require.NoError(t, err)
	refreshing = true
	require.ErrorIs(t, cache.Refresh(ctx), context.Canceled)
	require.NotEmpty(t, cache.Match("old.example", []string{"ads"}))
	require.Empty(t, cache.Match("discarded.example", []string{"ads"}))
	require.False(t, partial.committed)
}

func TestListInitialReadErrorRejectsPrefix(t *testing.T) {
	partial := &failingListReader{Reader: strings.NewReader("partial.example\n"), readErr: io.ErrUnexpectedEOF}
	downloader := refreshTestDownloader(func(context.Context, string) (io.ReadCloser, error) {
		return partial, nil
	})
	cfg := config.SourceLoading{Strategy: config.InitStrategyFailOnError, RefreshPeriod: -1}
	_, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg,
		map[string][]config.BytesSource{"ads": config.NewBytesSources("https://lists.example/denylist")}, downloader)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.False(t, partial.committed)
}

func TestListRefreshRejectsSourcesWithoutValidEntries(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		sibling bool
		wantErr bool
	}{
		{name: "one malformed line", body: "invalid host entry\n", wantErr: true},
		{name: "error budget not exceeded", body: strings.Repeat("invalid host entry\n", 5), wantErr: true},
		{name: "valid sibling cannot hide malformed source", body: "invalid host entry\n", sibling: true, wantErr: true},
		{name: "multiple wildcard columns", body: "*.ads.example *.tracker.example\n", wantErr: true},
		{name: "valid sibling cannot hide wildcard columns", body: "*.ads.example *.tracker.example\n", sibling: true, wantErr: true},
		{
			name:    "wildcard columns exceed error budget",
			body:    "new.example\n" + strings.Repeat("*.ads.example *.tracker.example\n", 6),
			wantErr: true,
		},
		{name: "clean empty source", body: "# intentionally empty\n\n"},
		{name: "valid entries within error budget", body: "invalid host entry\nnew.example\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refreshing atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/sibling":
					_, _ = fmt.Fprintln(w, "sibling.example")
				case refreshing.Load():
					w.Header().Set("ETag", "new")
					_, _ = fmt.Fprint(w, tc.body)
				default:
					w.Header().Set("ETag", "old")
					_, _ = fmt.Fprintln(w, "old.example")
				}
			}))
			t.Cleanup(server.Close)
			cfg, err := config.WithDefaults[config.SourceLoading]()
			require.NoError(t, err)
			cfg.Strategy = config.InitStrategyFailOnError
			cfg.RefreshPeriod = -1
			cfg.Downloads.CachePath = t.TempDir()
			sources := config.NewBytesSources(server.URL)
			if tc.sibling {
				sources = append(sources, config.NewBytesSources(server.URL+"/sibling")...)
			}
			downloader := newCachingDownloader(newDownloader(cfg.Downloads, nil), cfg.Downloads.CachePath)
			cache, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg,
				map[string][]config.BytesSource{"ads": sources}, downloader)
			require.NoError(t, err)
			refreshing.Store(true)
			err = cache.Refresh(t.Context())
			body, readErr := os.ReadFile(cacheFilePath(cfg.Downloads.CachePath, server.URL))
			require.NoError(t, readErr)
			if tc.wantErr {
				require.Error(t, err)
				require.NotEmpty(t, cache.Match("old.example", []string{"ads"}))
				require.Equal(t, "old.example\n", string(body))
				require.Equal(t, "old", cacheTestConditionalHeader(t, downloader, server.URL).Get("If-None-Match"))
			} else {
				require.NoError(t, err)
				require.Empty(t, cache.Match("old.example", []string{"ads"}))
				require.Equal(t, tc.body, string(body))
				if strings.Contains(tc.body, "new.example") {
					require.NotEmpty(t, cache.Match("new.example", []string{"ads"}))
				}
			}
			if tc.sibling {
				require.NotEmpty(t, cache.Match("sibling.example", []string{"ads"}))
			}
		})
	}
}

var _ = Describe("List refresh memory bound", func() {
	It("retains working rules when stripped regexes exceed the error budget", func(ctx context.Context) {
		var refreshing atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if refreshing.Load() {
				for range 6 {
					_, _ = fmt.Fprintln(w, `/trailing\/`)
				}

				return
			}
			_, _ = fmt.Fprintln(w, "blocked.example")
		}))
		DeferCleanup(server.Close)
		cfg, err := config.WithDefaults[config.SourceLoading]()
		Expect(err).To(Succeed())
		cfg.RefreshPeriod = -1
		cfg.Strategy = config.InitStrategyFailOnError
		cfg.MaxErrorsPerSource = 5
		cache, err := NewListCache(ctx, ListCacheTypeDenylist, cfg, map[string][]config.BytesSource{
			"ads": config.NewBytesSources(server.URL),
		}, NewDownloader(cfg.Downloads, nil))
		Expect(err).To(Succeed())
		refreshing.Store(true)
		Expect(cache.Refresh(ctx)).To(HaveOccurred())
		Expect(cache.Match("blocked.example", []string{"ads"})).To(Equal(map[string]string{"ads": "blocked.example"}))
	})

	It("rebuilds one group at a time when groupConcurrency is 1 while keeping old rules",
		func(ctx context.Context) {
			started := make(chan struct{}, 4)
			release := make(chan struct{})
			var refreshing atomic.Bool

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if refreshing.Load() {
					started <- struct{}{}
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					_, _ = fmt.Fprintln(w, "*.refreshed.test")
				}
				_, _ = fmt.Fprintln(w, "*.example.test")
			}))
			DeferCleanup(server.Close)
			DeferCleanup(func() { close(release) })

			cfg, err := config.WithDefaults[config.SourceLoading]()
			Expect(err).To(Succeed())
			cfg.RefreshPeriod = -1
			cfg.Strategy = config.InitStrategyFailOnError
			cfg.GroupConcurrency = 1
			cache, err := NewListCache(ctx, ListCacheTypeDenylist, cfg, map[string][]config.BytesSource{
				"one": config.NewBytesSources(server.URL),
				"two": config.NewBytesSources(server.URL),
			}, NewDownloader(cfg.Downloads, nil))
			Expect(err).To(Succeed())

			refreshing.Store(true)
			done := make(chan error, 2)
			for range 2 {
				go func() { done <- cache.Refresh(ctx) }()
			}

			for range 4 {
				Eventually(started).Should(Receive())
				Consistently(started, "50ms").ShouldNot(Receive())
				Expect(cache.Match("sub.example.test", []string{"one", "two"})).To(Equal(map[string]string{
					"one": "*.example.test", "two": "*.example.test",
				}))
				release <- struct{}{}
			}
			for range 2 {
				Eventually(done).Should(Receive(Succeed()))
			}
			Expect(cache.Match("sub.refreshed.test", []string{"one", "two"})).To(Equal(map[string]string{
				"one": "*.refreshed.test", "two": "*.refreshed.test",
			}))
		})
})

var _ = Describe("List group concurrency", func() {
	DescribeTable("selects the configured or automatic group limit",
		func(sourceConcurrency, groupConcurrency uint, groupCount int, want uint) {
			cache := ListCache{cfg: config.SourceLoading{
				Concurrency: sourceConcurrency, GroupConcurrency: groupConcurrency,
			}}
			Expect(cache.groupConcurrency(groupCount)).To(Equal(want))
		},
		Entry("explicit limit", uint(4), uint(8), 2, uint(8)),
		Entry("sequential override", uint(4), uint(1), 8, uint(1)),
		Entry("auto uses source slots", uint(4), uint(0), 8, uint(4)),
		Entry("auto caps at group count", uint(4), uint(0), 2, uint(2)),
		Entry("unlimited sources still limits groups", uint(0), uint(0), 3, uint(1)),
		Entry("empty groups never selects unlimited", uint(0), uint(0), 0, uint(1)),
	)

	It("loads no more than groupConcurrency groups at once", func(ctx context.Context) {
		started := make(chan struct{}, 8)
		release := make(chan struct{})

		var releaseOnce sync.Once

		releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
		DeferCleanup(releaseAll)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}

			select {
			case <-release:
			case <-r.Context().Done():
				return
			}

			_, _ = fmt.Fprintln(w, "*.example.test")
		}))
		DeferCleanup(server.Close)

		cfg, err := config.WithDefaults[config.SourceLoading]()
		Expect(err).To(Succeed())
		cfg.RefreshPeriod = -1
		cfg.Strategy = config.InitStrategyFailOnError
		cfg.Concurrency = 8 // per-source limit must not throttle the group limit
		cfg.GroupConcurrency = 2

		groupSources := make(map[string][]config.BytesSource, 4)
		for i := range 4 {
			groupSources[fmt.Sprintf("gr%d", i)] = config.NewBytesSources(server.URL)
		}

		done := make(chan error, 1)

		go func() {
			defer GinkgoRecover()

			_, err := NewListCache(ctx, ListCacheTypeDenylist, cfg, groupSources, NewDownloader(cfg.Downloads, nil))
			done <- err
		}()

		// Exactly two groups start; the other two wait for a slot.
		Eventually(started).Should(Receive())
		Eventually(started).Should(Receive())
		Consistently(started, "100ms").ShouldNot(Receive())

		releaseAll()

		Eventually(started).Should(Receive())
		Eventually(started).Should(Receive())
		Eventually(done, "5s").Should(Receive(Succeed()))
	})

	It("loads groups sequentially when groupConcurrency is 1", func(ctx context.Context) {
		started := make(chan struct{}, 4)
		release := make(chan struct{})

		var releaseOnce sync.Once

		releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
		DeferCleanup(releaseAll)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}

			select {
			case <-release:
			case <-r.Context().Done():
				return
			}

			_, _ = fmt.Fprintln(w, "*.example.test")
		}))
		DeferCleanup(server.Close)

		cfg, err := config.WithDefaults[config.SourceLoading]()
		Expect(err).To(Succeed())
		cfg.RefreshPeriod = -1
		cfg.Strategy = config.InitStrategyFailOnError
		cfg.GroupConcurrency = 1

		groupSources := make(map[string][]config.BytesSource, 2)
		for i := range 2 {
			groupSources[fmt.Sprintf("gr%d", i)] = config.NewBytesSources(server.URL)
		}

		done := make(chan error, 1)

		go func() {
			defer GinkgoRecover()

			_, err := NewListCache(ctx, ListCacheTypeDenylist, cfg, groupSources, NewDownloader(cfg.Downloads, nil))
			done <- err
		}()

		Eventually(started).Should(Receive())
		Consistently(started, "100ms").ShouldNot(Receive())

		releaseAll()

		Eventually(started).Should(Receive())
		Eventually(done, "5s").Should(Receive(Succeed()))
	})
})
