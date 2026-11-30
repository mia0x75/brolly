package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnonymousStatusBoundsConfigurationReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		credentials := config.Auth{Username: "admin", PasswordHash: "MOCK_HASH"}
		service := newAuthService(&config.Config{Auth: credentials})
		reads := 0
		service.load = func() (config.Auth, error) {
			reads++

			return credentials, nil
		}
		handler := authTestHandler(service)
		for range loginBurst {
			require.Equal(t, http.StatusOK, authTestRequest(handler, http.MethodGet, "/api/login", "").Code)
		}
		limited := authTestRequest(handler, http.MethodGet, "/api/login", "")
		assert.Equal(t, http.StatusTooManyRequests, limited.Code)
		assert.Equal(t, "1", limited.Header().Get("Retry-After"))
		assert.Equal(t, loginBurst, reads)
		assert.Empty(t, service.loginLimit.buckets)
		time.Sleep(time.Second)
		assert.Equal(t, http.StatusOK, authTestRequest(handler, http.MethodGet, "/api/login", "").Code)
	})
}

func TestUnknownSessionsSkipConfigurationReads(t *testing.T) {
	credentials := config.Auth{Username: "admin", PasswordHash: "MOCK_HASH"}
	service := newAuthService(&config.Config{Auth: credentials})
	reads := 0
	service.load = func() (config.Auth, error) {
		reads++

		return credentials, nil
	}
	handler := authTestHandler(service)
	unknown := base64.RawURLEncoding.EncodeToString(make([]byte, sessionTokenSize))
	for _, token := range []string{"", "MOCK_TOKEN", unknown} {
		assert.Equal(t, http.StatusUnauthorized, authTestRequest(handler, http.MethodGet, "/api/status", token).Code)
	}
	assert.Zero(t, reads)
	service.sessions[sha256.Sum256([]byte(unknown))] = authSession{expiresAt: time.Now().Add(time.Hour)}
	assert.Equal(t, http.StatusOK, authTestRequest(handler, http.MethodGet, "/api/status", unknown).Code)
	assert.Equal(t, 1, reads)
	credentials.Username = "replacement"
	assert.Equal(t, http.StatusUnauthorized, authTestRequest(handler, http.MethodGet, "/api/status", unknown).Code)
}

func TestAnonymousStatusHasGlobalReadBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := newAuthService(&config.Config{})
		reads := 0
		service.load = func() (config.Auth, error) {
			reads++

			return config.Auth{}, nil
		}
		handler := authTestHandler(service)
		for i := range globalLoginBurst + 1 {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil)
			request.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", i+1)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if i < globalLoginBurst {
				require.Equal(t, http.StatusOK, response.Code)
			} else {
				assert.Equal(t, http.StatusTooManyRequests, response.Code)
			}
		}
		assert.Equal(t, globalLoginBurst, reads)
	})
}

func TestSessionStatusSurvivesAnonymousBudget(t *testing.T) {
	for _, peer := range []string{"192.0.2.250:1234", "192.0.2.251:1234"} {
		t.Run(peer, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				credentials := config.Auth{Username: "MOCK_ADMIN", PasswordHash: "MOCK_HASH", TrustedIPs: []string{"192.0.2.250"}}
				service := newAuthService(&config.Config{Auth: credentials})
				service.load = func() (config.Auth, error) { return credentials, nil }
				token := base64.RawURLEncoding.EncodeToString(make([]byte, sessionTokenSize))
				service.sessions[sha256.Sum256([]byte(token))] = authSession{expiresAt: time.Now().Add(time.Hour), browser: true}
				handler := authTestHandler(service)
				for i := range globalLoginBurst {
					request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil)
					request.RemoteAddr = fmt.Sprintf("[2001:db8::%x]:1234", i+1)
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, request)
					require.Equal(t, http.StatusOK, response.Code)
				}
				for i := range loginBurst + 1 {
					request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil)
					request.RemoteAddr = peer
					request.AddCookie(&http.Cookie{Name: pageCookieName, Value: token})
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, request)
					if i == loginBurst {
						require.Equal(t, http.StatusTooManyRequests, response.Code)

						continue
					}
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
					var status struct {
						Enabled       bool `json:"enabled"`
						Authenticated bool `json:"authenticated"`
					}
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
					require.True(t, status.Enabled)
					require.True(t, status.Authenticated)
					require.NotContains(t, response.Body.String(), token)
				}
				credentials.Username = "MOCK_REPLACEMENT"
				request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil)
				request.RemoteAddr = "192.0.2.252:1234"
				request.AddCookie(&http.Cookie{Name: pageCookieName, Value: token})
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				require.Equal(t, http.StatusOK, response.Code)
				require.JSONEq(t, `{"enabled":true,"authenticated":false}`, response.Body.String())
				response = httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				require.Equal(t, http.StatusTooManyRequests, response.Code, "revoked sessions must use the anonymous budget")
			})
		})
	}
}

func TestInvalidStatusSessionsUseAnonymousBudget(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(strconv.FormatBool(expired), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				credentials := config.Auth{Username: "MOCK_ADMIN", PasswordHash: "MOCK_HASH"}
				service := newAuthService(&config.Config{Auth: credentials})
				reads := 0
				service.load = func() (config.Auth, error) {
					reads++

					return credentials, nil
				}
				token := base64.RawURLEncoding.EncodeToString(make([]byte, sessionTokenSize))
				if expired {
					service.sessions[sha256.Sum256([]byte(token))] = authSession{expiresAt: time.Now().Add(-time.Second), browser: true}
				}
				for i := range globalLoginBurst + 1 {
					request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/login", nil)
					request.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", i+1)
					request.AddCookie(&http.Cookie{Name: pageCookieName, Value: token})
					response := httptest.NewRecorder()
					service.loginStatus(response, request)
					if i < globalLoginBurst {
						require.Equal(t, http.StatusOK, response.Code)
						require.JSONEq(t, `{"enabled":true,"authenticated":false}`, response.Body.String())
					} else {
						require.Equal(t, http.StatusTooManyRequests, response.Code)
					}
				}
				require.Equal(t, globalLoginBurst, reads)
			})
		})
	}
}
