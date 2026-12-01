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
	first := fmt.Sprintf("auth: {username: admin}\n<<: {auth: {username: admin, passwordHash: %q}}\n", hash)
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
	require.ErrorContains(t, config.SetAuth(path, replacement), "effective credentials")
	unchanged, err := os.ReadFile(lastPath)
	require.NoError(t, err)
	assert.Equal(t, last, unchanged)
	assert.Equal(t, http.StatusOK, authTestRequest(handler, http.MethodGet, "/api/status", login.Token).Code)

	// An administrator can move the merge before auth, then safely retry the reset.
	first = fmt.Sprintf("<<: {auth: {username: admin, passwordHash: %q}}\nauth: {username: admin, passwordHash: %q}\n", hash, hash)
	require.NoError(t, os.WriteFile(firstPath, []byte(first), 0o600))
	require.NoError(t, config.SetAuth(path, replacement))
	assert.Equal(t, http.StatusUnauthorized, authTestRequest(handler, http.MethodGet, "/api/status", login.Token).Code)
	assert.Equal(t, http.StatusUnauthorized, authTestLoginAttempt(t, handler, "192.0.2.2:1234", authTestPassword).Code)
	fresh := authTestSignIn(t, handler, "MOCK_NEW_PASSWORD")
	assert.Equal(t, http.StatusOK, authTestRequest(handler, http.MethodGet, "/api/status", fresh.Token).Code)
}
