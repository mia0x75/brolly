package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthInvalidUTF8KeepsCredentials(t *testing.T) {
	saveCommandGlobals(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	before := []byte("auth: {username: admin, passwordHash: MOCK_HASH}\n")
	require.NoError(t, os.WriteFile(path, before, 0o600))
	cmd := NewRootCommand()
	cmd.SetIn(bytes.NewReader([]byte{'a', 0xff, 'b', '\n'}))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"auth", "--username", "admin", "--password-stdin", "--config", path})
	require.ErrorContains(t, cmd.Execute(), "UTF-8")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
