package lists

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/require"
)

func TestDownloaderUsesSelectedHTTPProxy(t *testing.T) {
	var directRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "http://redirect.example.test/list", http.StatusFound)

			return
		}
		_, _ = io.WriteString(w, "proxy-list.example\n")
	}))
	defer target.Close()
	proxyTarget, err := url.Parse(target.URL)
	require.NoError(t, err)
	proxyServer := httptest.NewServer(httputil.NewSingleHostReverseProxy(proxyTarget))
	defer proxyServer.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directRequests.Add(1)
		_, _ = io.WriteString(w, "direct-list.example\n")
	}))
	defer direct.Close()

	var dialCalls atomic.Int32
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyTarget)
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCalls.Add(1)

		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	defer transport.CloseIdleConnections()
	downloader := newDownloader(config.Downloader{Attempts: 1}, transport,
		map[string]config.Secret{"gateway": config.Secret(proxyServer.URL)})
	body, err := downloader.DownloadFileWithProxy(t.Context(), direct.URL, "gateway")
	require.NoError(t, err)
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, "proxy-list.example\n", string(data))
	require.Zero(t, directRequests.Load())
	require.Zero(t, dialCalls.Load(), "proxy endpoints must bypass bootstrap DNS")
	body, err = downloader.DownloadFile(t.Context(), direct.URL)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	body, err = downloader.DownloadFileWithProxy(t.Context(), direct.URL, "none")
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.EqualValues(t, 2, directRequests.Load())
	require.Positive(t, dialCalls.Load())
}

func TestDownloaderKeepsProxyAcrossRedirects(t *testing.T) {
	var targetRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetRequests.Add(1)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "http://redirect.example.test/list", http.StatusFound)

			return
		}
		_, _ = io.WriteString(w, "redirected.example\n")
	}))
	defer target.Close()
	proxyTarget, err := url.Parse(target.URL)
	require.NoError(t, err)
	proxyServer := httptest.NewServer(httputil.NewSingleHostReverseProxy(proxyTarget))
	defer proxyServer.Close()
	downloader := newDownloader(config.Downloader{Attempts: 1}, nil,
		map[string]config.Secret{"gateway": config.Secret(proxyServer.URL)})

	body, err := downloader.DownloadFileWithProxy(t.Context(), "http://source.example.test/start", "gateway")
	require.NoError(t, err)
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, "redirected.example\n", string(data))
	require.EqualValues(t, 2, targetRequests.Load())
}

func TestDownloadCacheIdentityIncludesProxySelection(t *testing.T) {
	url := "https://example.test/list.txt"
	dir := t.TempDir()
	require.Equal(t, cacheFilePath(dir, url), cacheFilePath(dir, url, "none"))
	require.NotEqual(t, cacheFilePath(dir, url), cacheFilePath(dir, url, "gateway"))
}

func TestCachingDownloaderUsesProxyClientForRefresh(t *testing.T) {
	var requests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == "proxy-list-v1" {
			w.WriteHeader(http.StatusNotModified)

			return
		}
		w.Header().Set("ETag", "proxy-list-v1")
		_, _ = fmt.Fprintln(w, "proxy-list.example")
	}))
	defer target.Close()
	proxyTarget, err := url.Parse(target.URL)
	require.NoError(t, err)
	proxyServer := httptest.NewServer(httputil.NewSingleHostReverseProxy(proxyTarget))
	defer proxyServer.Close()
	downloader := NewDownloader(config.Downloader{Attempts: 1, CachePath: t.TempDir()}, nil,
		map[string]config.Secret{"gateway": config.Secret(proxyServer.URL)})

	for range 2 {
		body, err := downloader.(proxyFileDownloader).DownloadFileWithProxy(t.Context(), target.URL, "gateway")
		require.NoError(t, err)
		data, err := io.ReadAll(body)
		require.NoError(t, err)
		require.NoError(t, CommitSource(body))
		require.NoError(t, body.Close())
		require.Equal(t, "proxy-list.example\n", string(data))
	}
	require.EqualValues(t, 2, requests.Load())
}
