package querylog

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/denyzer/config"
	"github.com/mia0x75/denyzer/log"
	"github.com/mia0x75/denyzer/storage"
	"github.com/stretchr/testify/require"
)

func TestFlushDiagnosticDoesNotBlockShutdown(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	restore := log.SaveSettings(log.Log())
	defer restore()
	w, err := NewAsyncLogWriter(context.Background(), filepath.Join(t.TempDir(), "failed.db"), config.QueryLogRetention{}, time.Hour, 1)
	require.NoError(t, err)
	require.NoError(t, storage.CloseDB())
	sink := &stalledLogOutput{entered: make(chan struct{}), release: make(chan struct{})}
	log.SetLevel(log.Log(), slog.LevelError)
	log.SetOutput(log.Log(), sink)
	defer func() {
		close(sink.release)
		_ = w.Close()
	}()
	w.Write(&LogEntry{Start: time.Now(), QuestionName: "failure.example."})
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("flush failure was not reported")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- w.CloseContext(ctx) }()
	select {
	case err := <-closed:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Error("shutdown waited for diagnostic output instead of its deadline")
	}
}

func TestCleanupDiagnosticDoesNotBlockShutdown(t *testing.T) {
	require.NoError(t, storage.CloseDB())
	t.Cleanup(func() { require.NoError(t, storage.CloseDB()) })
	restore := log.SaveSettings(log.Log())
	defer restore()
	sink := &stalledLogOutput{entered: make(chan struct{}), release: make(chan struct{})}
	log.SetLevel(log.Log(), slog.LevelDebug)
	log.SetOutput(log.Log(), sink)
	w, err := NewAsyncLogWriter(context.Background(), filepath.Join(t.TempDir(), "cleanup.db"), config.QueryLogRetention{}, time.Hour, 1)
	require.NoError(t, err)
	defer func() {
		close(sink.release)
		_ = w.Close()
	}()
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("cleanup diagnostic was not delivered")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- w.CloseContext(ctx) }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Error("shutdown waited for maintenance diagnostic output")
	}
}
