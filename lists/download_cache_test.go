package lists

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/require"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestDownloadCacheRedirectUsesNewResource(t *testing.T) {
	t.Parallel()
	for _, validator := range []struct{ name, response, request, value string }{
		{"etag", "ETag", "If-None-Match", `"revision-1"`},
		{"last modified", "Last-Modified", "If-Modified-Since", "Mon, 01 Jan 2024 00:00:00 GMT"},
	} {
		t.Run(validator.name, func(t *testing.T) {
			t.Parallel()
			var second atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/list" {
					target := "/first"
					if second.Load() {
						target = "/second"
					}
					http.Redirect(w, r, target, http.StatusFound)

					return
				}
				w.Header().Set(validator.response, validator.value)
				if r.Header.Get(validator.request) == validator.value {
					w.WriteHeader(http.StatusNotModified)

					return
				}
				_, _ = io.WriteString(w, r.URL.Path+".example\n")
			}))
			defer server.Close()
			dl := NewDownloader(config.Downloader{Attempts: 1, CachePath: t.TempDir()}, nil)
			read := func() string {
				t.Helper()
				body, err := dl.DownloadFile(t.Context(), server.URL+"/list")
				require.NoError(t, err)
				defer body.Close()
				data, err := io.ReadAll(body)
				require.NoError(t, err)
				require.NoError(t, CommitSource(body))

				return string(data)
			}
			require.Equal(t, "/first.example\n", read())
			second.Store(true)
			for range 3 {
				require.Equal(t, "/second.example\n", read())
			}
		})
	}
}

func TestDownloaderLimitsRedirects(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer server.Close()
	_, err := NewDownloader(config.Downloader{Attempts: 1}, nil).DownloadFile(t.Context(), server.URL)
	require.ErrorContains(t, err, "stopped after 10 redirects")
	require.EqualValues(t, 10, requests.Load())
}

func TestDownloadSizeTakesPriorityOverGzipChecksumError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		size     int64
		attempts int32
	}{
		{name: "within limit still retries", size: 64 << 20, attempts: 2},
		{name: "over limit does not retry or use stale cache", size: 64<<20 + 1, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			staging := t.TempDir()
			t.Setenv("TMPDIR", staging)
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			_, err := io.Copy(writer, &countedDownloadBody{remaining: tc.size})
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			payload := compressed.Bytes()
			const gzipTrailerBytes = 8
			// The last decompression read must return data and a checksum error together.
			payload[len(payload)-gzipTrailerBytes] ^= 1
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write(payload)
			}))
			defer server.Close()
			cacheDir := t.TempDir()
			path := cacheFilePath(cacheDir, server.URL)
			require.NoError(t, os.WriteFile(path, []byte("accepted.example\n"), 0o600))
			dl := NewDownloader(config.Downloader{Attempts: 2, CachePath: cacheDir}, nil)
			body, err := dl.DownloadFile(t.Context(), server.URL)
			if body != nil {
				t.Cleanup(func() { require.NoError(t, body.Close()) })
			}
			if tc.attempts == 1 {
				require.ErrorContains(t, err, "exceeds")
				require.Nil(t, body)
			} else {
				require.NoError(t, err)
				data, readErr := io.ReadAll(body)
				require.NoError(t, readErr)
				require.Equal(t, "accepted.example\n", string(data))
			}
			require.Equal(t, tc.attempts, attempts.Load())
			cached, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "accepted.example\n", string(cached))
			files, err := os.ReadDir(staging)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

func TestOversizedRefreshPreservesAcceptedRulesAndCache(t *testing.T) {
	var refresh atomic.Bool
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if refresh.Load() {
			attempts.Add(1)
			w.Header().Set("Content-Length", "67108865")
			w.Header().Set("ETag", "oversized")
			_, _ = io.WriteString(w, "partial.example\n")

			return
		}
		w.Header().Set("ETag", "accepted")
		_, _ = io.WriteString(w, "accepted.example\n")
	}))
	defer server.Close()
	cfg, err := config.WithDefaults[config.SourceLoading]()
	require.NoError(t, err)
	cfg.Strategy = config.InitStrategyFailOnError
	cfg.RefreshPeriod = -1
	cfg.Downloads.Attempts = 2
	cfg.Downloads.CachePath = t.TempDir()
	dl := newCachingDownloader(newDownloader(cfg.Downloads, nil), cfg.Downloads.CachePath)
	cache, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg,
		map[string][]config.BytesSource{"ads": config.NewBytesSources(server.URL)}, dl)
	require.NoError(t, err)
	refresh.Store(true)
	require.ErrorContains(t, cache.Refresh(t.Context()), "exceeds")
	require.EqualValues(t, 1, attempts.Load())
	require.NotEmpty(t, cache.Match("accepted.example", []string{"ads"}))
	require.Empty(t, cache.Match("partial.example", []string{"ads"}))
	body, err := os.ReadFile(cacheFilePath(cfg.Downloads.CachePath, server.URL))
	require.NoError(t, err)
	require.Equal(t, "accepted.example\n", string(body))
	require.Equal(t, "accepted", cacheTestConditionalHeader(t, dl, server.URL).Get("If-None-Match"))
	files, err := os.ReadDir(cfg.Downloads.CachePath)
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func TestDownloadCachePublishesBodyAndValidatorsTogether(t *testing.T) {
	dir := t.TempDir()
	cache := newCachingDownloader(nil, dir)
	const link = "https://lists.example/test"
	path := cacheFilePath(dir, link)
	require.NoError(t, os.WriteFile(path, []byte("seed"), 0o600))
	reader, err := cache.serveAndStore(link, &downloadResponse{
		body: io.NopCloser(strings.NewReader("new")), header: http.Header{"Etag": {"new-tag"}},
	})
	require.NoError(t, err)
	_, err = io.CopyN(io.Discard, reader, 3)
	require.NoError(t, err)
	cache.mu.Lock()
	closed := make(chan error, 1)
	go func() { closed <- CommitSource(reader) }()
	select {
	case closeErr := <-closed:
		cache.mu.Unlock()
		t.Fatalf("cache publication did not acquire the validators lock: %v", closeErr)
	case <-time.After(50 * time.Millisecond):
	}
	body, err := os.ReadFile(path)
	cache.mu.Unlock()
	require.NoError(t, err)
	require.Equal(t, "seed", string(body), "the body must not be replaced while validator publication is locked")
	require.NoError(t, <-closed)
	require.NoError(t, reader.Close())
	body, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(body))
	require.Equal(t, "new-tag", cacheTestConditionalHeader(t, cache, link).Get("If-None-Match"))
	reader, err = cache.serveAndStore(link, &downloadResponse{body: io.NopCloser(strings.NewReader("without validators")), header: http.Header{}})
	require.NoError(t, err)
	require.NoError(t, CommitSource(reader))
	require.NoError(t, reader.Close())
	require.Empty(t, cacheTestConditionalHeader(t, cache, link))
}

func cacheTestConditionalHeader(t *testing.T, downloader *cachingDownloader, link string) http.Header {
	t.Helper()
	header, cached := downloader.conditionalHeader(link)
	if cached != nil {
		require.NoError(t, cached.Close())
	}

	return header
}

func TestDownloadCacheDoesNotPublishAfterReadError(t *testing.T) {
	dir := t.TempDir()
	cache := newCachingDownloader(nil, dir)
	const link = "https://lists.example/interrupted"
	path := cacheFilePath(dir, link)
	require.NoError(t, os.WriteFile(path, []byte("accepted.example\n"), 0o600))

	reader, err := cache.serveAndStore(link, &downloadResponse{
		body:   &readErrorThenEOF{},
		header: http.Header{},
	})
	require.NoError(t, err)
	_, err = io.ReadAll(reader)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.ErrorIs(t, CommitSource(reader), io.ErrUnexpectedEOF)
	require.NoError(t, reader.Close())

	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "accepted.example\n", string(body))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

type readErrorThenEOF struct {
	read bool
}

func (r *readErrorThenEOF) Read(p []byte) (int, error) {
	if r.read {
		return 0, io.EOF
	}
	r.read = true
	data := []byte("partial.example\n")
	copy(p, data)

	return len(data), io.ErrUnexpectedEOF
}

func (r *readErrorThenEOF) Close() error { return nil }

var _ = Describe("Download cache helpers", func() {
	Describe("cacheFilePath", func() {
		It("is deterministic and hex-encoded per URL", func() {
			p1 := cacheFilePath("/cache", "http://example.com/list.txt")
			p2 := cacheFilePath("/cache", "http://example.com/list.txt")
			p3 := cacheFilePath("/cache", "http://example.com/other.txt")

			Expect(p1).Should(Equal(p2))
			Expect(p1).ShouldNot(Equal(p3))
			Expect(filepath.Dir(p1)).Should(Equal("/cache"))
			Expect(filepath.Base(p1)).Should(HaveLen(64)) // sha256 hex
		})
	})

	Describe("openCached", func() {
		It("returns a reader with the cached content (hit)", func() {
			dir := GinkgoT().TempDir()
			url := "http://example.com/list.txt"
			content := []byte("cached body")

			Expect(os.WriteFile(cacheFilePath(dir, url), content, 0o600)).Should(Succeed())

			rc, err := openCached(dir, url)
			Expect(err).Should(Succeed())

			defer rc.Close()

			got, err := io.ReadAll(rc)
			Expect(err).Should(Succeed())
			Expect(got).Should(Equal(content))
		})

		It("returns an os.ErrNotExist error when the cache file is absent (miss)", func() {
			dir := GinkgoT().TempDir()

			_, err := openCached(dir, "http://absent")
			Expect(err).Should(HaveOccurred())
			Expect(errors.Is(err, os.ErrNotExist)).Should(BeTrue())
		})
	})
})

var _ = Describe("NewDownloader cache selection", func() {
	var dlCfg config.Downloader

	BeforeEach(func() {
		var err error
		dlCfg, err = config.WithDefaults[config.Downloader]()
		Expect(err).Should(Succeed())
	})

	It("returns a plain downloader when cachePath is empty", func() {
		_, ok := NewDownloader(dlCfg, nil).(*httpDownloader)
		Expect(ok).Should(BeTrue())
	})

	It("returns a caching downloader and creates the dir when cachePath is set", func() {
		dir := filepath.Join(GinkgoT().TempDir(), "sub", "cache")
		dlCfg.CachePath = dir

		_, ok := NewDownloader(dlCfg, nil).(*cachingDownloader)
		Expect(ok).Should(BeTrue())
		Expect(dir).Should(BeADirectory())
	})

	It("degrades to a plain downloader when the dir cannot be created", func() {
		blocker := filepath.Join(GinkgoT().TempDir(), "blocker")
		Expect(os.WriteFile(blocker, []byte("x"), 0o600)).Should(Succeed())
		dlCfg.CachePath = filepath.Join(blocker, "cache") // parent is a regular file, so MkdirAll fails on all platforms

		_, ok := NewDownloader(dlCfg, nil).(*httpDownloader)
		Expect(ok).Should(BeTrue())
	})
})

var _ = Describe("cachingDownloader", func() {
	var (
		dir   string
		sut   *cachingDownloader
		dlCfg config.Downloader
	)

	BeforeEach(func() {
		var err error
		dlCfg, err = config.WithDefaults[config.Downloader]()
		Expect(err).Should(Succeed())
		dlCfg.Attempts = 1
		dlCfg.Cooldown = config.Duration(time.Millisecond)

		dir = GinkgoT().TempDir()
		sut = newCachingDownloader(newDownloader(dlCfg, nil), dir)
	})

	readAll := func(r io.ReadCloser) string {
		defer r.Close()
		buf := new(strings.Builder)
		_, err := io.Copy(buf, r)
		Expect(err).Should(Succeed())
		Expect(CommitSource(r)).Should(Succeed())

		return buf.String()
	}

	When("a 200 response is downloaded", func() {
		It("returns the body and writes it to disk", func(ctx context.Context) {
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				_, _ = rw.Write([]byte("a.com\nb.com"))
			}))
			DeferCleanup(server.Close)

			reader, err := sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			Expect(readAll(reader)).Should(Equal("a.com\nb.com")) // draining to EOF finalizes the cache file

			onDisk, err := os.ReadFile(cacheFilePath(dir, server.URL))
			Expect(err).Should(Succeed())
			Expect(string(onDisk)).Should(Equal("a.com\nb.com"))

			entries, err := os.ReadDir(dir)
			Expect(err).Should(Succeed())
			Expect(entries).Should(HaveLen(1)) // no leftover temp file
		})
	})

	When("the source is accepted before EOF", func() {
		It("drains the rest of the body into the cache file and leaves no temp file", func(ctx context.Context) {
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				_, _ = rw.Write([]byte("a.com\nb.com\nc.com"))
			}))
			DeferCleanup(server.Close)

			reader, err := sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())

			buf := make([]byte, 3)
			_, _ = reader.Read(buf) // read a little, but not to EOF
			Expect(CommitSource(reader)).Should(Succeed())
			Expect(reader.Close()).Should(Succeed())

			// Explicit acceptance drains unread data before publishing the cache.
			onDisk, err := os.ReadFile(cacheFilePath(dir, server.URL))
			Expect(err).Should(Succeed())
			Expect(string(onDisk)).Should(Equal("a.com\nb.com\nc.com"))

			entries, err := os.ReadDir(dir)
			Expect(err).Should(Succeed())
			Expect(entries).Should(HaveLen(1)) // cache file only, no leftover temp
		})
	})

	When("the source answers with a permanent HTTP error after a copy was cached", func() {
		It("surfaces the error instead of serving the stale cached copy", func(ctx context.Context) {
			var fail bool
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				if fail {
					http.Error(rw, "gone", http.StatusNotFound)

					return
				}

				_, _ = rw.Write([]byte("a.com\nb.com"))
			}))
			DeferCleanup(server.Close)

			reader, err := sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			Expect(readAll(reader)).Should(Equal("a.com\nb.com")) // cached on disk

			fail = true // source now reachable but returns 404

			_, err = sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(MatchError(ContainSubstring("status code 404")))
			Expect(cacheFilePath(dir, server.URL)).Should(BeAnExistingFile()) // stale copy kept, just not served
		})
	})

	When("a 304 is received but the cache file is missing", func() {
		It("forces a full download and re-creates the cache file", func(ctx context.Context) {
			var bodyBytes int

			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				if req.Header.Get("If-None-Match") == `"v1"` {
					rw.WriteHeader(http.StatusNotModified)

					return
				}

				rw.Header().Set("ETag", `"v1"`)
				n, _ := rw.Write([]byte("a.com\nb.com"))
				bodyBytes += n
			}))
			DeferCleanup(server.Close)

			// First download stores the body + ETag.
			reader, err := sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			Expect(readAll(reader)).Should(Equal("a.com\nb.com"))
			bytesAfterFirst := bodyBytes

			// Remove the cache file so the next 304 must fall back to a full GET.
			Expect(os.Remove(cacheFilePath(dir, server.URL))).Should(Succeed())

			reader, err = sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			Expect(readAll(reader)).Should(Equal("a.com\nb.com"))

			Expect(bodyBytes).Should(BeNumerically(">", bytesAfterFirst)) // body re-downloaded
			Expect(cacheFilePath(dir, server.URL)).Should(BeAnExistingFile())
		})
	})

	When("a download fails after a copy was cached", func() {
		It("does not replace cancellation with a stale cached response", func(ctx context.Context) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("fresh.test"))
			}))
			DeferCleanup(server.Close)
			Expect(os.WriteFile(cacheFilePath(dir, server.URL), []byte("cached.test"), 0o600)).Should(Succeed())
			child, cancel := context.WithCancel(ctx)
			cancel()
			reader, err := sut.DownloadFile(child, server.URL)
			Expect(errors.Is(err, context.Canceled)).Should(BeTrue())
			Expect(reader).Should(BeNil())
		})

		It("serves the stale cached copy instead of failing", func(ctx context.Context) {
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				_, _ = rw.Write([]byte("a.com\nb.com"))
			}))
			DeferCleanup(server.Close)

			reader, err := sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			Expect(readAll(reader)).Should(Equal("a.com\nb.com"))

			server.Close() // source is now unreachable

			reader, err = sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			Expect(readAll(reader)).Should(Equal("a.com\nb.com")) // from disk
		})
	})

	When("a download fails and nothing was cached", func() {
		It("returns the error", func(ctx context.Context) {
			_, err := sut.DownloadFile(ctx, "http://127.0.0.1:1/never")
			Expect(err).Should(MatchError(ContainSubstring("failed to download")))
		})
	})

	When("a previously downloaded source is unchanged", func() {
		It("sends conditional headers and serves the 304 from disk without a body transfer", func(ctx context.Context) {
			var (
				requests  int
				bodyBytes int
			)

			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				requests++
				if req.Header.Get("If-None-Match") == `"v1"` {
					rw.WriteHeader(http.StatusNotModified)

					return
				}

				rw.Header().Set("ETag", `"v1"`)
				n, _ := rw.Write([]byte("a.com\nb.com"))
				bodyBytes += n
			}))
			DeferCleanup(server.Close)

			// First download: 200, stores body + ETag.
			reader, err := sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			Expect(readAll(reader)).Should(Equal("a.com\nb.com"))

			bytesAfterFirst := bodyBytes

			// Second download: conditional, 304, served from disk.
			reader, err = sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			Expect(readAll(reader)).Should(Equal("a.com\nb.com"))

			Expect(requests).Should(Equal(2))
			Expect(bodyBytes).Should(Equal(bytesAfterFirst)) // no second body transfer
		})
	})
})

var _ = Describe("tolerantFileWriter", func() {
	It("swallows write errors, flags failure, and skips further writes", func() {
		fw := &failingWriter{}
		tw := &tolerantFileWriter{w: fw}

		n, err := tw.Write([]byte("hello"))
		Expect(err).Should(Succeed()) // never propagates the underlying error
		Expect(n).Should(Equal(5))
		Expect(tw.failed).Should(BeTrue())
		Expect(fw.calls).Should(Equal(1))

		n, err = tw.Write([]byte("world"))
		Expect(err).Should(Succeed())
		Expect(n).Should(Equal(5))
		Expect(fw.calls).Should(Equal(1)) // underlying not called again after failure
	})

	It("passes writes through to the underlying writer on the happy path", func() {
		var buf bytes.Buffer
		tw := &tolerantFileWriter{w: &buf}

		n, err := tw.Write([]byte("abc"))
		Expect(err).Should(Succeed())
		Expect(n).Should(Equal(3))
		Expect(tw.failed).Should(BeFalse())
		Expect(buf.String()).Should(Equal("abc"))
	})
})

type failingWriter struct{ calls int }

func (w *failingWriter) Write(p []byte) (int, error) {
	w.calls++

	return 0, errors.New("simulated disk-full write error")
}
