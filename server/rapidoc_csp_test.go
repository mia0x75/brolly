package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/web"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

func TestAPIDocsCSRFScriptAuthorizedByCSP(t *testing.T) {
	assets, err := web.Assets()
	require.NoError(t, err)
	handler, err := newSecureFileServer(assets)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/rapidoc.html", nil))
	require.Equal(t, http.StatusOK, response.Code)
	root, err := html.Parse(strings.NewReader(response.Body.String()))
	require.NoError(t, err)
	var script string
	for node := range root.Descendants() {
		if node.Type != html.ElementNode || node.DataAtom != atom.Script {
			continue
		}
		for _, attr := range node.Attr {
			if attr.Key == "id" && attr.Val == "brolly-api-csrf" && node.FirstChild != nil {
				script = node.FirstChild.Data
			}
		}
	}
	require.NotEmpty(t, script)
	scripts := cspTestDirective(response.Header().Get("Content-Security-Policy"), "script-src")
	require.Contains(t, scripts, cspTestHash(script))
	require.NotContains(t, scripts, "'unsafe-inline'")
	require.NotContains(t, scripts, "'unsafe-eval'")
}
