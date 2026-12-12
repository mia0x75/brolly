package lists

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/require"
)

func TestDownloadRetriesIncompleteBody(t *testing.T) {
	for _, failure := range []string{"truncated", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					w.Header().Set("Content-Length", "128")
					_, _ = fmt.Fprintln(w, "partial.example")
					_ = http.NewResponseController(w).Flush()
					if failure == "timeout" {
						<-r.Context().Done()
					}

					return
				}
				_, _ = fmt.Fprintln(w, "fresh.example")
			}))
			defer server.Close()
			dl := newDownloader(config.Downloader{
				Attempts: 2, Cooldown: config.Duration(time.Millisecond),
				Timeout: config.Duration(time.Second), ReadTimeout: config.Duration(30 * time.Millisecond),
			}, nil)
			reader, err := dl.DownloadFile(t.Context(), server.URL)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reader.Close() })
			body, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Equal(t, "fresh.example\n", string(body))
			require.EqualValues(t, 2, requests.Load())
			require.NoError(t, reader.Close())
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

func TestDownloadSharesHeaderAndBodyRetryBudget(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}
		w.Header().Set("Content-Length", "128")
		_, _ = fmt.Fprintln(w, "partial.example")
	}))
	defer server.Close()
	dl := newDownloader(config.Downloader{Attempts: 2, Cooldown: config.Duration(time.Millisecond)}, nil)
	link := server.URL + "?token=MOCK_TOKEN"
	reader, err := dl.DownloadFile(t.Context(), link)
	if reader != nil {
		defer reader.Close()
	}
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NotContains(t, err.Error(), "MOCK_TOKEN")
	require.Nil(t, reader)
	require.EqualValues(t, 2, requests.Load())
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestRefreshRetriesBodyWithoutPublishingPartialRules(t *testing.T) {
	var refresh atomic.Bool
	var attempts atomic.Int32
	retrying := make(chan struct{})
	resume := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	conditionalHeaders := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !refresh.Load() {
			w.Header().Set("ETag", "old")
			_, _ = fmt.Fprintln(w, "old.example")

			return
		}
		conditionalHeaders <- r.Header.Get("If-None-Match")
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Length", "128")
			w.Header().Set("ETag", "partial")
			_, _ = fmt.Fprintln(w, "partial.example")

			return
		}
		close(retrying)
		select {
		case <-resume:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("ETag", "fresh")
		_, _ = fmt.Fprintln(w, "fresh.example")
	}))
	defer server.Close()
	defer cancel()
	cfg, err := config.WithDefaults[config.SourceLoading]()
	require.NoError(t, err)
	cfg.Strategy = config.InitStrategyFailOnError
	cfg.RefreshPeriod = -1
	cfg.Downloads.Attempts = 2
	cfg.Downloads.Cooldown = config.Duration(time.Millisecond)
	cfg.Downloads.CachePath = t.TempDir()
	dl := newCachingDownloader(newDownloader(cfg.Downloads, nil), cfg.Downloads.CachePath)
	cache, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg,
		map[string][]config.BytesSource{"ads": config.NewBytesSources(server.URL)}, dl)
	require.NoError(t, err)
	refresh.Store(true)
	result := make(chan error, 1)
	go func() { result <- cache.Refresh(ctx) }()
	select {
	case <-retrying:
	case err := <-result:
		t.Fatalf("refresh stopped before retrying: %v", err)
	case <-time.After(time.Second):
		t.Fatal("refresh did not retry the incomplete body")
	}
	require.NotEmpty(t, cache.Match("old.example", []string{"ads"}))
	require.Empty(t, cache.Match("partial.example", []string{"ads"}))
	body, err := os.ReadFile(cacheFilePath(cfg.Downloads.CachePath, server.URL))
	require.NoError(t, err)
	require.Equal(t, "old.example\n", string(body))
	require.Equal(t, "old", cacheTestConditionalHeader(t, dl, server.URL).Get("If-None-Match"))
	close(resume)
	require.NoError(t, <-result)
	require.EqualValues(t, 2, attempts.Load())
	require.Equal(t, "old", <-conditionalHeaders)
	require.Equal(t, "old", <-conditionalHeaders)
	require.NotEmpty(t, cache.Match("fresh.example", []string{"ads"}))
	require.Empty(t, cache.Match("partial.example", []string{"ads"}))
	require.Empty(t, cache.Match("old.example", []string{"ads"}))
	body, err = os.ReadFile(cacheFilePath(cfg.Downloads.CachePath, server.URL))
	require.NoError(t, err)
	require.Equal(t, "fresh.example\n", string(body))
	require.Equal(t, "fresh", cacheTestConditionalHeader(t, dl, server.URL).Get("If-None-Match"))
	files, err := os.ReadDir(cfg.Downloads.CachePath)
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func TestDownloadCancelsDuringBody(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	started := make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = fmt.Fprintln(w, "partial.example")
		_ = http.NewResponseController(w).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dl := newDownloader(config.Downloader{Attempts: 3, Cooldown: config.Duration(time.Hour)}, nil)
	result := make(chan error, 1)
	go func() {
		reader, err := dl.DownloadFile(ctx, server.URL)
		if reader != nil {
			_, err = io.Copy(io.Discard, reader)
			_ = reader.Close()
		}
		result <- err
	}()
	<-started
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("body cancellation did not stop the download")
	}
	require.EqualValues(t, 1, requests.Load())
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestIncompleteDownloadKeepsLastGoodDiskCopy(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("ETag", "good")
			_, _ = fmt.Fprintln(w, "old.example")

			return
		}
		w.Header().Set("ETag", "partial")
		w.Header().Set("Content-Length", "128")
		_, _ = fmt.Fprintln(w, "partial.example")
	}))
	defer server.Close()
	cfg, err := config.WithDefaults[config.SourceLoading]()
	require.NoError(t, err)
	cfg.Strategy = config.InitStrategyFailOnError
	cfg.RefreshPeriod = -1
	cfg.Downloads.Attempts = 2
	cfg.Downloads.Cooldown = config.Duration(time.Millisecond)
	cfg.Downloads.CachePath = t.TempDir()
	dl := newCachingDownloader(newDownloader(cfg.Downloads, nil), cfg.Downloads.CachePath)
	cache, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg,
		map[string][]config.BytesSource{"ads": config.NewBytesSources(server.URL)}, dl)
	require.NoError(t, err)
	require.NoError(t, cache.Refresh(t.Context()))
	require.EqualValues(t, 3, requests.Load())
	require.NotEmpty(t, cache.Match("old.example", []string{"ads"}))
	require.Empty(t, cache.Match("partial.example", []string{"ads"}))
	body, err := os.ReadFile(cacheFilePath(cfg.Downloads.CachePath, server.URL))
	require.NoError(t, err)
	require.Equal(t, "old.example\n", string(body))
	require.Equal(t, "good", cacheTestConditionalHeader(t, dl, server.URL).Get("If-None-Match"))
	files, err := os.ReadDir(cfg.Downloads.CachePath)
	require.NoError(t, err)
	require.Len(t, files, 1)
}
