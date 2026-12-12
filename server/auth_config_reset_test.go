package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectoryAuthResetVerifiesEffectiveCredentials(t *testing.T) {
	path := t.TempDir()
	hash, err := auth.HashPassword([]byte(authTestPassword))
	require.NoError(t, err)
	firstPath := filepath.Join(path, "a.yml")
	first := fmt.Sprintf("auth: {username: admin, passwordHash: %q}\n<<: {auth: {username: admin, passwordHash: %q}}\n", hash, hash)
	require.NoError(t, os.WriteFile(firstPath, []byte(first), 0o600))
	lastPath := filepath.Join(path, "z.yml")
	last := []byte("log: {level: info}\n")
	require.NoError(t, os.WriteFile(lastPath, last, 0o600))
	cfg, err := config.LoadConfig(path, true)
	require.NoError(t, err)
	handler := authTestHandler(newAuthService(cfg))
	login := authTestSignIn(t, handler, authTestPassword)
	newHash, err := auth.HashPassword([]byte("MOCK_NEW_PASSWORD"))
	require.NoError(t, err)
	replacement := config.Auth{Username: "admin", PasswordHash: newHash}
	require.NoError(t, config.SetAuth(path, replacement))
	unchanged, err := os.ReadFile(firstPath)
	require.NoError(t, err)
	assert.Equal(t, []byte(first), unchanged)
	assert.Equal(t, http.StatusUnauthorized, authTestRequest(handler, http.MethodGet, "/api/status", login.Token).Code)
	assert.Equal(t, http.StatusUnauthorized, authTestLoginAttempt(t, handler, "192.0.2.2:1234", authTestPassword).Code)
	fresh := authTestSignIn(t, handler, "MOCK_NEW_PASSWORD")
	assert.Equal(t, http.StatusOK, authTestRequest(handler, http.MethodGet, "/api/status", fresh.Token).Code)
}
