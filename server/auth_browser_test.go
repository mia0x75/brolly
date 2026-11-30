package server

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func authTestBrowserRequest(t *testing.T, handler http.Handler, method, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, "https://management.example"+path, nil)
	if cookie != nil {
		request.AddCookie(cookie)
	}
	request.Header.Set("X-Brolly-Csrf", "1")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	return response
}

func authTestBrowserSignIn(t *testing.T, handler http.Handler) *http.Cookie {
	t.Helper()
	body, err := json.Marshal(map[string]string{"username": "admin", "password": authTestPassword})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"https://management.example/api/login", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Brolly-Session", "cookie")
	request.Header.Set("X-Brolly-Csrf", "1")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Empty(t, response.Body.String(), "browser login must not export a credential")
	result := response.Result()
	defer result.Body.Close()
	cookies := result.Cookies()
	require.Len(t, cookies, 1)

	return cookies[0]
}

func TestBrowserSessionDoesNotExportCredentials(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	handler := authTestHandler(newAuthService(&config.Config{Auth: config.Auth{Username: "admin", PasswordHash: hash}}))
	cookie := authTestBrowserSignIn(t, handler)
	assert.Equal(t, "__Host-brolly_session", cookie.Name)
	assert.True(t, cookie.HttpOnly)
	assert.True(t, cookie.Secure)
	assert.Equal(t, http.SameSiteStrictMode, cookie.SameSite)
	assert.Equal(t, "/", cookie.Path)
	assert.Empty(t, cookie.Domain)
	assert.Zero(t, cookie.MaxAge)
	assert.True(t, cookie.Expires.IsZero())
	status := authTestBrowserRequest(t, handler, http.MethodGet, "/api/login", cookie)
	require.Equal(t, http.StatusOK, status.Code)
	assert.JSONEq(t, `{"enabled":true,"authenticated":true}`, status.Body.String())
	assert.NotContains(t, status.Body.String(), cookie.Value)
	assert.Equal(t, http.StatusOK, authTestBrowserRequest(t, handler, http.MethodGet, "/api/status", cookie).Code)
	assert.Equal(t, http.StatusOK, authTestBrowserRequest(t, handler, http.MethodPost, "/api/query", cookie).Code)
	assert.Equal(t, http.StatusUnauthorized, authTestRequest(handler, http.MethodGet, "/api/status", cookie.Value).Code)
}

func TestLoginSessionModeIsExplicit(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	service := newAuthService(&config.Config{Auth: config.Auth{Username: "admin", PasswordHash: hash}})
	for _, tc := range []struct {
		name   string
		values []string
		status int
	}{
		{name: "CLI default", status: http.StatusOK},
		{name: "browser cookie", values: []string{"cookie"}, status: http.StatusNoContent},
		{name: "unsupported mode", values: []string{"MOCK_MODE"}, status: http.StatusBadRequest},
		{name: "duplicate mode", values: []string{"cookie", "cookie"}, status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/login",
				strings.NewReader(`{"username":"admin","password":"`+authTestPassword+`"}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Brolly-Csrf", "1")
			if tc.values != nil {
				request.Header["X-Brolly-Session"] = tc.values
			}
			response := httptest.NewRecorder()
			service.login(response, request)
			require.Equal(t, tc.status, response.Code)
			if tc.status == http.StatusOK {
				var result authTestLogin
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
				assert.NotEmpty(t, result.Token)
				assert.Empty(t, response.Header().Get("Set-Cookie"))
			}
		})
	}
}

func TestCookieCannotIssueBearerOrAuthenticateWithBearerSession(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	handler := authTestHandler(newAuthService(&config.Config{Auth: config.Auth{Username: "admin", PasswordHash: hash}}))
	cookie := authTestBrowserSignIn(t, handler)
	response := authTestBrowserRequest(t, handler, http.MethodPost, "/api/login", cookie)
	assert.NotEqual(t, http.StatusOK, response.Code)
	assert.NotContains(t, response.Body.String(), cookie.Value)
	cli := authTestLoginAttempt(t, handler, "192.0.2.1:1234", authTestPassword)
	require.Equal(t, http.StatusOK, cli.Code)
	var session authTestLogin
	require.NoError(t, json.Unmarshal(cli.Body.Bytes(), &session))
	require.NotEmpty(t, session.Token)
	assert.Empty(t, cli.Header().Get("Set-Cookie"))
	assert.Equal(t, http.StatusOK, authTestRequest(handler, http.MethodPost, "/api/query", session.Token).Code)
	assert.Equal(t, http.StatusUnauthorized, authTestBrowserRequest(t, handler, http.MethodGet,
		"/api/status", &http.Cookie{Name: cookie.Name, Value: session.Token}).Code)
	status := authTestBrowserRequest(t, handler, http.MethodGet, "/api/login", &http.Cookie{Name: cookie.Name, Value: session.Token})
	assert.JSONEq(t, `{"enabled":true,"authenticated":false}`, status.Body.String())
}

func TestAuthorizationNeverFallsBackToCookie(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	handler := authTestHandler(newAuthService(&config.Config{Auth: config.Auth{Username: "admin", PasswordHash: hash}}))
	cookie := authTestBrowserSignIn(t, handler)
	for _, tc := range []struct {
		name   string
		values []string
	}{
		{name: "empty", values: []string{""}},
		{name: "invalid", values: []string{"Bearer MOCK_TOKEN"}},
		{name: "wrong scheme", values: []string{"Basic MOCK_TOKEN"}},
		{name: "duplicate", values: []string{"Bearer MOCK_TOKEN", "Bearer MOCK_OTHER_TOKEN"}},
		{name: "browser secret as bearer", values: []string{"Bearer " + cookie.Value}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://management.example/", nil)
			request.AddCookie(cookie)
			request.Header["Authorization"] = tc.values
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			assert.NotEqual(t, http.StatusOK, response.Code)
		})
	}
	t.Run("duplicate cookies including an empty value", func(t *testing.T) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://management.example/api/status", nil)
		request.AddCookie(&http.Cookie{Name: cookie.Name})
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		assert.Equal(t, http.StatusUnauthorized, response.Code)
	})
}

func TestCookieWritesRequireCSRFHeaderAndSameOrigin(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	handler := authTestHandler(newAuthService(&config.Config{Auth: config.Auth{Username: "admin", PasswordHash: hash}}))
	cookie := authTestBrowserSignIn(t, handler)
	for _, tc := range []struct {
		name      string
		csrf      string
		origin    string
		fetchSite string
		status    int
	}{
		{name: "same origin", csrf: "1", origin: "https://management.example", fetchSite: "same-origin", status: 200},
		{name: "missing metadata with custom header", csrf: "1", status: 200},
		{name: "missing custom header", origin: "https://management.example", status: 403},
		{name: "wrong custom header", csrf: "MOCK_INVALID", status: 403},
		{name: "cross site", csrf: "1", fetchSite: "cross-site", status: 403},
		{name: "same site is not same origin", csrf: "1", fetchSite: "same-site", status: 403},
		{name: "other port", csrf: "1", origin: "https://management.example:444", status: 403},
		{name: "null origin", csrf: "1", origin: "null", status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://management.example/api/query", nil)
			request.AddCookie(cookie)
			request.Header.Set("X-Brolly-Csrf", tc.csrf)
			request.Header.Set("Origin", tc.origin)
			request.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			assert.Equal(t, tc.status, response.Code)
		})
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://management.example/api/login",
		strings.NewReader(`{"username":"admin","password":"`+authTestPassword+`"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Brolly-Session", "cookie")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code)
}

func TestBrowserLogoutOnlyRevokesRequestSession(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	handler := authTestHandler(newAuthService(&config.Config{Auth: config.Auth{Username: "admin", PasswordHash: hash}}))
	first := authTestBrowserSignIn(t, handler)
	second := authTestBrowserSignIn(t, handler)
	response := authTestBrowserRequest(t, handler, http.MethodPost, "/api/logout", first)
	require.Equal(t, http.StatusNoContent, response.Code)
	assert.Empty(t, response.Header().Get("Set-Cookie"), "a late response must preserve a newer shared cookie")
	assert.Equal(t, http.StatusUnauthorized, authTestBrowserRequest(t, handler, http.MethodGet, "/api/status", first).Code)
	assert.Equal(t, http.StatusOK, authTestBrowserRequest(t, handler, http.MethodGet, "/api/status", second).Code)
}

func TestBrowserSessionRecheckReportsConfigurationFailure(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	credentials := config.Auth{Username: "admin", PasswordHash: hash}
	for _, operation := range []string{"status", "login"} {
		t.Run(operation, func(t *testing.T) {
			service := newAuthService(&config.Config{Auth: credentials})
			handler := authTestHandler(service)
			cookie := authTestBrowserSignIn(t, handler)
			reads := 0
			service.load = func() (config.Auth, error) {
				reads++
				if reads > 1 {
					return config.Auth{}, errors.New("MOCK_CONFIG_UNAVAILABLE")
				}

				return credentials, nil
			}
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil)
			request.AddCookie(cookie)
			if operation == "login" {
				request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/login",
					strings.NewReader(`{"username":"admin","password":"`+authTestPassword+`"}`))
				request.Header.Set("Content-Type", jsonContentType)
				request.Header.Set("X-Brolly-Session", "cookie")
				request.Header.Set("X-Brolly-Csrf", "1")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			assert.Equal(t, http.StatusServiceUnavailable, response.Code)
			assert.Equal(t, 2, reads)
			assert.Empty(t, response.Header().Get("Set-Cookie"))
			assert.Empty(t, service.sessions)
		})
	}
}

func TestBrowserSessionExpiryAndRestart(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	cfg := &config.Config{Auth: config.Auth{Username: "admin", PasswordHash: hash}}
	service := newAuthService(cfg)
	handler := authTestHandler(service)
	cookie := authTestBrowserSignIn(t, handler)
	key := sha256.Sum256([]byte(cookie.Value))
	session := service.sessions[key]
	assert.WithinDuration(t, time.Now().Add(sessionTTL), session.expiresAt, time.Second)
	restarted := authTestHandler(newAuthService(cfg))
	assert.Equal(t, http.StatusUnauthorized, authTestBrowserRequest(t, restarted, http.MethodGet, "/api/status", cookie).Code)
	session.expiresAt = time.Now()
	service.sessions[key] = session
	assert.Equal(t, http.StatusUnauthorized, authTestBrowserRequest(t, handler, http.MethodGet, "/api/status", cookie).Code)
	assert.JSONEq(t, `{"enabled":true,"authenticated":false}`,
		authTestBrowserRequest(t, handler, http.MethodGet, "/api/login", cookie).Body.String())
}
