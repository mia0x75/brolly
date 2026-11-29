package server

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/denyzer/config"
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
	service.sessions[sha256.Sum256([]byte(unknown))] = time.Now().Add(time.Hour)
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
