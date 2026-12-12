package lists

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/require"
)

func TestFailedRefreshKeepsLastGoodDiskCopy(t *testing.T) {
	var bad atomic.Bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if bad.Load() {
			w.Header().Set("ETag", "bad")
			_, _ = fmt.Fprintln(w, "new.example\n"+strings.Repeat("invalid host entry\n", 6))

			return
		}
		w.Header().Set("ETag", "good")
		_, _ = fmt.Fprintln(w, "old.example")
	}))
	defer source.Close()
	cfg, err := config.WithDefaults[config.SourceLoading]()
	require.NoError(t, err)
	cfg.Strategy = config.InitStrategyFailOnError
	cfg.RefreshPeriod = -1
	cfg.Downloads.CachePath = t.TempDir()
	cfg.Downloads.Attempts = 1
	sources := map[string][]config.BytesSource{"ads": config.NewBytesSources(source.URL)}
	downloader := newCachingDownloader(newDownloader(cfg.Downloads, nil), cfg.Downloads.CachePath)
	cache, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg, sources, downloader)
	require.NoError(t, err)
	bad.Store(true)
	require.Error(t, cache.Refresh(t.Context()))
	require.NotEmpty(t, cache.Match("old.example", []string{"ads"}))
	body, err := os.ReadFile(cacheFilePath(cfg.Downloads.CachePath, source.URL))
	require.NoError(t, err)
	require.Equal(t, "old.example\n", string(body))
	require.Equal(t, "good", cacheTestConditionalHeader(t, downloader, source.URL).Get("If-None-Match"))
	files, err := os.ReadDir(cfg.Downloads.CachePath)
	require.NoError(t, err)
	require.Len(t, files, 1)
	source.Close()
	restarted, err := NewListCache(t.Context(), ListCacheTypeDenylist, cfg, sources, NewDownloader(cfg.Downloads, nil))
	require.NoError(t, err)
	require.NotEmpty(t, restarted.Match("old.example", []string{"ads"}))
}
