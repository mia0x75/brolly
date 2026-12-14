package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestListRefreshRouteKeepsBindingsAfterBlockingReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	const initial = `blocking:
  denylists:
    old:
      - |
        old.example
  clientGroupsBlock:
    default: [old]
  loading:
    refreshPeriod: 0
`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	cfg, err := config.LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
	require.NoError(t, err)
	bootstrap, err := resolver.NewBootstrap(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bootstrap.Close()) })
	blocking, err := resolver.NewReloadableBlockingResolver(t.Context(), cfg, bootstrap)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, blocking.CloseContext(ctx))
	})
	caching, err := resolver.NewCachingResolver(t.Context(), cfg.Caching, cfg.DNSSEC)
	require.NoError(t, err)
	chain := resolver.Chain(resolver.NewStatsResolver(t.Context(), cfg.Statistics), blocking, caching, resolver.NewNoOpResolver())
	srv := &Server{cfg: cfg, queryResolver: chain}
	impl, err := srv.createOpenAPIInterfaceImpl()
	require.NoError(t, err)
	router, err := createAdminRouter(impl, blocking, srv.cacheEntryCount, cfg)
	require.NoError(t, err)
	const updated = `blocking:
  denylists:
    family:
      - |
        new.example
  allowlists:
    family:
      - |
        trusted.example
  clientGroupsBlock:
    default: [family]
  blockType: refused
  loading:
    refreshPeriod: 0
`
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o600))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/lists/refresh", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	answer, err := chain.Resolve(t.Context(), &model.Request{Req: new(dns.Msg).SetQuestion("new.example.", dns.TypeA)})
	require.NoError(t, err)
	require.Equal(t, dns.RcodeRefused, answer.Res.Rcode)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/stats/lists", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, `{"denylistGroups":1,"listedDomains":1,"allowlistDomains":1}`, response.Body.String())
	require.NoError(t, os.WriteFile(path, []byte("blocking:\n  blockType: invalid\n"), 0o600))
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/lists/refresh", nil))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Contains(t, response.Body.String(), "unknown blockType")
	answer, err = chain.Resolve(t.Context(), &model.Request{Req: new(dns.Msg).SetQuestion("new.example.", dns.TypeA)})
	require.NoError(t, err)
	require.Equal(t, dns.RcodeRefused, answer.Res.Rcode)
}
