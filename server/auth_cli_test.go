package server_test

import (
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/cmd"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/server"
	"github.com/stretchr/testify/require"
)

func TestManagementCommandsReleaseRealServerSessions(t *testing.T) {
	t.Cleanup(log.SaveSettings(log.Log()))
	hash, err := auth.HashPassword([]byte("MOCK_PASSWORD"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "synthetic.yml")
	data := fmt.Sprintf("ports: {admin: '127.0.0.1:4000'}\nlog: {level: error}\nauth: {username: MOCK_ADMIN, passwordHash: %q}\n", hash)
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	cfg, err := config.LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
	require.NoError(t, err)
	handler, count := server.NewAuthTestHandler(cfg, 127)
	httpServer := httptest.NewTLSServer(handler)
	defer httpServer.Close()
	endpoint, err := url.Parse(httpServer.URL)
	require.NoError(t, err)
	for range 2 {
		command := cmd.NewRootCommand()
		command.SetContext(t.Context())
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
		command.SetIn(strings.NewReader("MOCK_PASSWORD\n"))
		command.SetArgs([]string{
			"--config", path, "--apiHost", endpoint.Hostname(), "--apiPort", endpoint.Port(),
			"--insecure", "cache", "flush", "--password-stdin",
		})
		require.NoError(t, command.Execute())
		require.Equal(t, 127, count(), "the finished command must leave the server's session capacity unchanged")
	}
}
