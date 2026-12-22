package server

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/resolver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestStaticDoHPathsRegisterEndpoints(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/", "/dns-query", "/custom/dns-query/"} {
		t.Run(path, func(t *testing.T) {
			cfg, err := config.WithDefaults[config.Config]()
			require.NoError(t, err)
			cfg.Ports.DOHPath = path
			srv := &Server{cfg: &cfg, queryResolver: resolver.NewHealthCheckResolver()}
			router := chi.NewRouter()
			srv.registerDoHEndpoints(router, &cfg)
			query := new(dns.Msg).SetQuestion("healthcheck.brolly.", dns.TypeA)
			wire, err := query.Pack()
			require.NoError(t, err)
			for _, target := range []string{path, strings.TrimRight(path, "/") + "/", strings.TrimRight(path, "/") + "/alice"} {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					t.Run(method+target, func(t *testing.T) {
						url := target
						var body io.Reader
						if method == http.MethodGet {
							url += "?dns=" + base64.RawURLEncoding.EncodeToString(wire)
						} else {
							body = bytes.NewReader(wire)
						}
						request := httptest.NewRequestWithContext(t.Context(), method, url, body)
						request.Header.Set("Content-Type", "application/dns-message")
						response := httptest.NewRecorder()
						router.ServeHTTP(response, request)
						require.Equal(t, http.StatusOK, response.Code)
						reply := new(dns.Msg)
						require.NoError(t, reply.Unpack(response.Body.Bytes()))
						require.Equal(t, query.Question, reply.Question)
						require.Equal(t, dns.RcodeSuccess, reply.Rcode)
					})
				}
			}
		})
	}
}
