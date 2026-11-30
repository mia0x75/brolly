package server

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cspTestHash(text string) string {
	digest := sha256.Sum256([]byte(text))

	return "'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
}

func cspTestDirective(policy, name string) []string {
	for directive := range strings.SplitSeq(policy, ";") {
		parts := strings.Fields(directive)
		if len(parts) > 0 && parts[0] == name {
			return parts[1:]
		}
	}

	return nil
}

func TestManagementCSPRejectsInlineScriptPolicy(t *testing.T) {
	handler := newAuthService(&config.Config{}).middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil))
	policy := response.Header().Get("Content-Security-Policy")
	assert.NotEmpty(t, policy)
	assert.NotContains(t, cspTestDirective(policy, "script-src"), "'unsafe-inline'")
	assert.NotContains(t, cspTestDirective(policy, "script-src"), "'unsafe-eval'")
	assert.Equal(t, []string{"'none'"}, cspTestDirective(policy, "script-src-attr"))
}

func TestSecureFileServerPagePolicies(t *testing.T) {
	const rootScript = "window.root = 'a&amp;b';\n"
	const loginScript = "\nwindow.login = true;\n"
	const style = "body { color: red; }"
	files := fstest.MapFS{
		"index.html":       {Data: []byte("<script>" + rootScript + "</script><style>" + style + "</style>")},
		"login/index.html": {Data: []byte("<SCRIPT>\r\nwindow.login = true;\r\n</SCRIPT>")},
		"error.html":       {Data: []byte("<script src='/app.js'>ignored</script><script src=''>also ignored</script>")},
		"app.js":           {Data: []byte("window.external = true;")},
	}
	handler, err := newSecureFileServer(files)
	require.NoError(t, err)
	for _, tc := range []struct {
		path   string
		status int
		script string
		style  string
		other  string
	}{
		{path: "/", status: 200, script: rootScript, style: style, other: loginScript},
		{path: "/login/", status: 200, script: loginScript, other: rootScript},
		{path: "/login/../", status: 200, script: rootScript, style: style, other: loginScript},
		{path: "/error.html", status: 200, other: rootScript},
		{path: "/app.js", status: 200, other: rootScript},
		{path: "/missing/", status: 404, other: rootScript},
		{path: "/index.html", status: 301},
		{path: "/login", status: 301},
		{path: "/login/index.html", status: 301},
	} {
		t.Run(tc.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil))
			require.Equal(t, tc.status, response.Code)
			policy := response.Header().Get("Content-Security-Policy")
			scripts := cspTestDirective(policy, "script-src")
			styles := cspTestDirective(policy, "style-src-elem")
			assert.NotContains(t, scripts, "'unsafe-inline'")
			assert.NotContains(t, scripts, "'unsafe-eval'")
			if tc.script != "" {
				assert.Contains(t, scripts, cspTestHash(tc.script))
			}
			if tc.style != "" {
				assert.Contains(t, styles, cspTestHash(tc.style))
			}
			if tc.other != "" {
				assert.NotContains(t, scripts, cspTestHash(tc.other))
			}
			assert.NotContains(t, scripts, cspTestHash("ignored"))
			assert.NotContains(t, scripts, cspTestHash("also ignored"))
		})
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	assert.Equal(t, "<script>"+rootScript+"</script><style>"+style+"</style>", response.Body.String(), "hashing must not rewrite HTML")
}

type cspReadFailureFS struct{ fs.FS }

func (f cspReadFailureFS) Open(name string) (fs.File, error) {
	if name == "index.html" {
		return nil, errors.New("MOCK_ASSET_READ_FAILURE")
	}

	return f.FS.Open(name)
}

func TestSecureFileServerFailsClosed(t *testing.T) {
	files := cspReadFailureFS{fstest.MapFS{"index.html": {Data: []byte("<script>safe()</script>")}}}
	handler, err := newSecureFileServer(files)
	require.Error(t, err)
	assert.Nil(t, handler)
}

func TestSecureFileServerStyleNonce(t *testing.T) {
	const bootstrap = "globalThis.__webpack_nonce__ = document.currentScript.nonce"
	const marker = "__BROLLY_STYLE_NONCE__"
	const unchanged = "window.literal = '__BROLLY_STYLE_NONCE__'"
	document := "<script id=\"brolly-style-nonce\" nonce=\"" + marker + "\">" + bootstrap +
		"</script><script>" + unchanged + "</script>"
	handler, err := newSecureFileServer(fstest.MapFS{"index.html": {Data: []byte(document)}})
	require.NoError(t, err)
	var previous string
	for range 2 {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		require.Equal(t, http.StatusOK, response.Code)
		policy := response.Header().Get("Content-Security-Policy")
		var nonce string
		for _, source := range cspTestDirective(policy, "style-src-elem") {
			if value, ok := strings.CutPrefix(source, "'nonce-"); ok {
				nonce = strings.TrimSuffix(value, "'")
			}
		}
		require.NotEmpty(t, nonce)
		assert.GreaterOrEqual(t, len(nonce), 24)
		assert.NotEqual(t, marker, nonce)
		assert.NotEqual(t, previous, nonce)
		assert.Contains(t, response.Body.String(), "nonce=\""+nonce+"\"")
		assert.Contains(t, response.Body.String(), unchanged, "nonce replacement must not change script contents")
		scripts := cspTestDirective(policy, "script-src")
		assert.Contains(t, scripts, cspTestHash(bootstrap))
		assert.Contains(t, scripts, cspTestHash(unchanged))
		assert.NotContains(t, scripts, "'nonce-"+nonce+"'", "the runtime style nonce must never authorize scripts")
		assert.Equal(t, int64(response.Body.Len()), response.Result().ContentLength)
		previous = nonce
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	request.Header.Set("Range", "bytes=0-6")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusPartialContent, response.Code)
	assert.Equal(t, "<script", response.Body.String())
}
