package lists

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/evt"
	"github.com/stretchr/testify/require"
)

func TestPrepareListCacheRejectsPartialAndPublishesNothing(t *testing.T) {
	var events atomic.Int32
	handler := func(ListCacheType, string, int) { events.Add(1) }
	require.NoError(t, evt.Bus().Subscribe(evt.BlockingCacheGroupChanged, handler))
	t.Cleanup(func() { require.NoError(t, evt.Bus().Unsubscribe(evt.BlockingCacheGroupChanged, handler)) })
	cfg, err := config.WithDefaults[config.SourceLoading]()
	require.NoError(t, err)
	cfg.Strategy = config.InitStrategyFast
	downloader := refreshTestDownloader(func(context.Context, string) (io.ReadCloser, error) {
		return nil, errors.New("source unavailable")
	})
	_, err = PrepareListCache(t.Context(), ListCacheTypeDenylist, cfg, map[string][]config.BytesSource{
		"ads": append(config.NewBytesSources("https://lists.example/failed"), config.TextBytesSource("partial.example")),
	}, downloader)
	require.ErrorContains(t, err, "source unavailable")
	require.Zero(t, events.Load())
	cache, err := PrepareListCache(t.Context(), ListCacheTypeDenylist, cfg, map[string][]config.BytesSource{
		"ads": {config.TextBytesSource("complete.example")},
	}, refreshTestDownloader(func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("unexpected.example\n")), nil
	}))
	require.NoError(t, err)
	require.NotEmpty(t, cache.Match("complete.example", []string{"ads"}))
	require.Zero(t, events.Load())
}
