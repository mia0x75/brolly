package server

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mia0x75/brolly/config"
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
			srv := &Server{cfg: &cfg}
			router := chi.NewRouter()
			srv.registerDoHEndpoints(router, &cfg)
			query := new(dns.Msg).SetQuestion("healthcheck.brolly.", dns.TypeA)
			wire, err := query.Pack()
			require.NoError(t, err)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				path+"?dns="+base64.RawURLEncoding.EncodeToString(wire), nil))
			require.Equal(t, http.StatusOK, response.Code)
			reply := new(dns.Msg)
			require.NoError(t, reply.Unpack(response.Body.Bytes()))
			require.Equal(t, query.Question, reply.Question)
			require.Equal(t, dns.RcodeSuccess, reply.Rcode)
		})
	}
}
