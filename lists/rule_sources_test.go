package lists

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/require"
)

func TestListCacheExplainsRulesBySource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "denylist.txt")
	require.NoError(t, os.WriteFile(path, []byte("shared.example\nfile-only.example\n"), 0o600))
	sources := []config.BytesSource{
		{Type: config.BytesSourceTypeText, From: "shared.example\nINLINE-only.example\n/regex-only.example/\n*.WILD.example.\n"},
		{Type: config.BytesSourceTypeFile, From: path},
	}
	list := newListCache(ListCacheTypeDenylist, config.SourceLoading{}, map[string][]config.BytesSource{"ads": sources}, nil)
	require.NoError(t, list.createCacheForGroup(t.Context(), NewSourceLoader(0), "ads", sources))

	for _, tc := range []struct {
		query string
		rule  string
		kind  string
		want  []string
	}{
		{query: "inline-only.example", rule: "inline-only.example", kind: "exact", want: []string{"inline"}},
		{query: "regex-only.example", rule: "/regex-only.example/", kind: "regex", want: []string{"inline"}},
		{query: "www.wild.example", rule: "*.wild.example", kind: "wildcard", want: []string{"inline"}},
		{query: "file-only.example", rule: "file-only.example", kind: "exact", want: []string{"file://" + path}},
		{query: "shared.example", rule: "shared.example", kind: "exact", want: []string{"inline", "file://" + path}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			matches, details := list.Explain(tc.query, []string{"ads"})
			require.Equal(t, tc.rule, matches["ads"])
			require.Len(t, details, len(tc.want))
			for i, source := range tc.want {
				require.Equal(t, source, details[i].Source)
				require.Equal(t, tc.kind, details[i].RuleType)
				require.Equal(t, tc.rule, details[i].Rule)
			}
		})
	}
}

func TestListCacheExplainsRemoteAndCachedSources(t *testing.T) {
	source := config.BytesSource{
		Type: config.BytesSourceTypeHttp,
		From: "https://MOCK_USER:MOCK_TOKEN@lists.example/denylist?token=MOCK_TOKEN#MOCK_TOKEN",
	}
	downloader := refreshTestDownloader(func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("remote.example\n")), nil
	})
	cfg := config.SourceLoading{Downloads: config.Downloader{CachePath: t.TempDir()}}
	list := newListCache(ListCacheTypeDenylist, cfg, map[string][]config.BytesSource{"ads": {source}}, downloader)
	for _, name := range []string{"download", "cached file"} {
		t.Run(name, func(t *testing.T) {
			sources := []config.BytesSource{source}
			if name == "cached file" {
				path := cacheFilePath(cfg.Downloads.CachePath, source.From, source.Proxy)
				require.NoError(t, os.WriteFile(path, []byte("remote.example\n"), 0o600))
				sources = []config.BytesSource{{Type: config.BytesSourceTypeFile, From: path}}
			}
			require.NoError(t, list.createCacheForGroup(t.Context(), NewSourceLoader(0), "ads", sources))
			_, details := list.Explain("remote.example", []string{"ads"})
			require.Len(t, details, 1)
			require.Equal(t, "https://REDACTED@lists.example/denylist?REDACTED", details[0].Source)
		})
	}
}
