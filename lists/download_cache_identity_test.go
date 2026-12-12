package lists

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDownloadCacheValidatorsFollowAcceptedBody(t *testing.T) {
	for _, duringRequest := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace_during_request_%t", duringRequest), func(t *testing.T) {
			t.Parallel()
			var version atomic.Int32
			version.Store(1)
			var replace atomic.Bool
			var old io.ReadCloser
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tag := fmt.Sprintf("v%d", version.Load())
				if r.Header.Get("If-None-Match") == tag {
					if replace.Swap(false) {
						assert.NoError(t, CommitSource(old))
					}
					w.WriteHeader(http.StatusNotModified)

					return
				}
				w.Header().Set("ETag", tag)
				_, _ = fmt.Fprintf(w, "%s.example\n", tag)
			}))
			defer server.Close()
			cfg := config.Downloader{Attempts: 1, CachePath: t.TempDir()}
			first, second := NewDownloader(cfg, nil), NewDownloader(cfg, nil)
			var err error
			old, err = first.DownloadFile(t.Context(), server.URL)
			require.NoError(t, err)
			defer old.Close()
			version.Store(2)
			read := func() string {
				t.Helper()
				body, err := second.DownloadFile(t.Context(), server.URL)
				require.NoError(t, err)
				defer body.Close()
				data, err := io.ReadAll(body)
				require.NoError(t, err)
				require.NoError(t, CommitSource(body))

				return string(data)
			}
			require.Equal(t, "v2.example\n", read())
			if duringRequest {
				replace.Store(true)
			} else {
				require.NoError(t, CommitSource(old))
			}
			for range 3 {
				require.Equal(t, "v2.example\n", read(), "a 304 must serve the body its validators describe")
			}
		})
	}
}
