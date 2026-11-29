package resolver

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/mia0x75/denyzer/config"
	"github.com/mia0x75/denyzer/querylog"
	"github.com/stretchr/testify/require"
)

type shutdownQueryLogWriter struct {
	querylog.NoneWriter

	closes atomic.Int32
}

func (w *shutdownQueryLogWriter) CloseContext(context.Context) error {
	w.closes.Add(1)

	return nil
}

func TestConsoleQueryLogClosesOnlyDuringExplicitShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r, err := NewQueryLoggingResolver(ctx, config.QueryLog{
			Type: config.QueryLogTypeConsole, CreationAttempts: 1,
		})
		require.NoError(t, err)
		writer := &shutdownQueryLogWriter{}
		r.writer = writer
		cancel()
		synctest.Wait()
		require.Zero(t, writer.closes.Load(), "request cancellation must leave closing to the server's drain sequence")
		require.NoError(t, r.CloseContext(t.Context()))
		require.EqualValues(t, 1, writer.closes.Load())
	})
}
