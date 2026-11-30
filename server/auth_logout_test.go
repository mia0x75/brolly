package server

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogoutDoesNotChangeSharedPageCookie(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	for _, cookieSession := range []string{"same", "different", "absent"} {
		t.Run(cookieSession, func(t *testing.T) {
			handler := authTestHandler(newAuthService(&config.Config{
				Auth: config.Auth{Username: "admin", PasswordHash: hash},
			}))
			first := authTestSignIn(t, handler, authTestPassword)
			firstCookie := &http.Cookie{Name: pageCookieName, Value: first.Token}
			second := authTestSignIn(t, handler, authTestPassword)
			secondCookie := authTestBrowserSignIn(t, handler)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/logout", nil)
			request.Header.Set("Authorization", "Bearer "+first.Token)
			switch cookieSession {
			case "same":
				request.AddCookie(firstCookie)
			case "different":
				request.AddCookie(secondCookie)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusNoContent, recorder.Code)
			assert.Empty(t, recorder.Header().Get("Set-Cookie"))
			assert.Equal(t, http.StatusUnauthorized, authTestRequest(handler, http.MethodGet, "/api/status", first.Token).Code)
			assert.Equal(t, http.StatusOK, authTestRequest(handler, http.MethodGet, "/api/status", second.Token).Code)
			page := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			page.AddCookie(secondCookie)
			recorder = httptest.NewRecorder()
			handler.ServeHTTP(recorder, page)
			assert.Equal(t, http.StatusOK, recorder.Code)
		})
	}
}

func TestLateLogoutResponsePreservesNewPageCookie(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	handler := authTestHandler(newAuthService(&config.Config{
		Auth: config.Auth{Username: "admin", PasswordHash: hash},
	}))
	firstCookie := authTestBrowserSignIn(t, handler)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/logout", nil)
	request.Header.Set("X-Brolly-Csrf", "1")
	request.AddCookie(firstCookie)
	logoutResponse := httptest.NewRecorder()
	handler.ServeHTTP(logoutResponse, request)
	require.Equal(t, http.StatusNoContent, logoutResponse.Code)

	secondCookie := authTestBrowserSignIn(t, handler)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	origin := &url.URL{Scheme: "https", Host: "management.example"}
	jar.SetCookies(origin, []*http.Cookie{secondCookie})
	response := logoutResponse.Result()
	defer response.Body.Close()
	jar.SetCookies(origin, response.Cookies())

	status := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil)
	for _, cookie := range jar.Cookies(origin) {
		status.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, status)
	assert.JSONEq(t, `{"enabled":true,"authenticated":true}`, recorder.Body.String())
	assert.Equal(t, http.StatusOK, authTestBrowserRequest(t, handler, http.MethodGet, "/api/status", secondCookie).Code)
}

func TestLateExpiredPageResponsePreservesNewPageCookie(t *testing.T) {
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	handler := authTestHandler(newAuthService(&config.Config{
		Auth: config.Auth{Username: "admin", PasswordHash: hash},
	}))
	firstCookie := authTestBrowserSignIn(t, handler)
	require.Equal(t, http.StatusNoContent,
		authTestBrowserRequest(t, handler, http.MethodPost, "/api/logout", firstCookie).Code)

	page := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	page.AddCookie(firstCookie)
	pageResponse := httptest.NewRecorder()
	handler.ServeHTTP(pageResponse, page)
	require.Equal(t, http.StatusSeeOther, pageResponse.Code)

	secondCookie := authTestBrowserSignIn(t, handler)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	origin := &url.URL{Scheme: "https", Host: "management.example"}
	jar.SetCookies(origin, []*http.Cookie{secondCookie})
	response := pageResponse.Result()
	defer response.Body.Close()
	jar.SetCookies(origin, response.Cookies())

	status := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil)
	for _, cookie := range jar.Cookies(origin) {
		status.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, status)
	assert.JSONEq(t, `{"enabled":true,"authenticated":true}`, recorder.Body.String())
	assert.Equal(t, http.StatusOK, authTestBrowserRequest(t, handler, http.MethodGet, "/api/status", secondCookie).Code)
}
