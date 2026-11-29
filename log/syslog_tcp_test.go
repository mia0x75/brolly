//go:build !windows && !plan9

package log

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"log/syslog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTCPSyslogWriteDeadline(t *testing.T) {
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	cfg := DefaultConfig().Syslog
	cfg.Network, cfg.Address = "tcp", listener.Addr().String()
	writer, err := newSyslogWriter(cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, writer.closeSyslog()) }()
	writer.(*tcpSyslogWriter).fallback = io.Discard
	peer, err := listener.Accept()
	require.NoError(t, err)
	defer peer.Close()
	require.NoError(t, peer.(*net.TCPConn).SetReadBuffer(1024))
	done := make(chan error, 1)
	go func() { done <- writer.writeRecord(slog.LevelInfo, []byte(strings.Repeat("x", 16<<20))) }()
	select {
	case err := <-done:
		require.Error(t, err, "a stalled TCP receiver must cause a bounded failure")
	case <-time.After(3 * time.Second):
		require.NoError(t, listener.Close())
		require.NoError(t, peer.Close())
		require.Error(t, <-done)
		t.Fatal("TCP syslog write exceeded its deadline")
	}
}

func TestTCPSyslogFallbackKeepsRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		var fallback bytes.Buffer
		writer := &tcpSyslogWriter{conn: conn, fallback: &fallback}
		require.Error(t, writer.writeRecord(slog.LevelInfo, []byte("blocked record\n")))
		require.Contains(t, fallback.String(), "using stderr instead")
		require.Contains(t, fallback.String(), "blocked record")
		require.NoError(t, writer.writeRecord(slog.LevelError, []byte("next record\n")))
		require.Contains(t, fallback.String(), "next record")
		require.NoError(t, writer.closeSyslog())
	})
}

func TestTCPSyslogFormat(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	writer := &tcpSyslogWriter{conn: conn, fallback: io.Discard, facility: syslog.LOG_LOCAL0, hostname: "host", tag: "MOCK_TAG"}
	defer func() { require.NoError(t, writer.closeSyslog()) }()
	done := make(chan error, 1)
	go func() { done <- writer.writeRecord(slog.LevelWarn, []byte("first\nsecond\n")) }()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(3*time.Second)))
	reader := bufio.NewReader(peer)
	for _, message := range []string{"first", "second"} {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(line, "<132>"))
		require.Contains(t, line, " host MOCK_TAG[")
		require.True(t, strings.HasSuffix(line, ": "+message+"\n"))
	}
	require.NoError(t, <-done)
}
