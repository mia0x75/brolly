package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDoHTrustedProxyRateBuckets(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		t.Run(strconv.FormatBool(trusted), func(t *testing.T) {
			fixture := "upstreams: {groups: {default: [192.0.2.53]}}\n"
			if trusted {
				fixture += "trustedProxies: [192.0.2.10]\n"
			}
			path := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(path, []byte(fixture), 0o600))
			cfg, err := config.LoadConfig(path, true)
			require.NoError(t, err)
			upstream := resolver.NewMockChainedResolver(t)
			count := 1
			if trusted {
				count = 2
			}
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
				return &model.Response{Res: new(dns.Msg).SetReply(req.Req)}, nil
			}).Times(count)
			limiter := resolver.NewRateLimitingResolver(t.Context(), config.RateLimit{Enable: true, Rate: 1, Burst: 1, IPv4Prefix: 32, IPv6Prefix: 64})
			srv := &Server{cfg: cfg, queryResolver: resolver.Chain(limiter, upstream)}
			raw, err := new(dns.Msg).SetQuestion("host.example.", dns.TypeA).Pack()
			require.NoError(t, err)
			for i, client := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.1"} {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/dns-query", bytes.NewReader(raw))
				req.RemoteAddr = "192.0.2.10:1234"
				req.Header.Set(contentTypeHeader, dnsContentType)
				req.Header.Set("X-Forwarded-For", client)
				rec := httptest.NewRecorder()
				srv.dohPostRequestHandler(rec, req)
				status := http.StatusTooManyRequests
				if i == 0 || (trusted && i == 1) {
					status = http.StatusOK
				}
				require.Equal(t, status, rec.Code)
				require.Equal(t, "192.0.2.10:1234", req.RemoteAddr)
			}
			service := newAuthService(cfg)
			for i := range loginBurst + 1 {
				req := httptest.NewRequestWithContext(t.Context(), "GET", "/api/login", nil)
				req.RemoteAddr = "192.0.2.10:1234"
				req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i+1))
				require.Equal(t, "192.0.2.10", clientKey(req))
				require.False(t, cfg.Auth.IsTrustedIP([]byte{192, 0, 2, 10}))
				require.Equal(t, i < loginBurst, service.statusLimit.allow(clientKey(req)))
			}
		})
	}
}
