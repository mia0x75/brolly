package resolver

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/require"
)

func TestQUICExchangeCancellationKeepsConnection(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"response length", "response body"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			serverTLS, client := newQUICLifecycleTestClient(t)
			listener, err := quic.ListenAddr("127.0.0.1:0", serverTLS, &quic.Config{MaxIncomingStreams: 1})
			require.NoError(t, err)
			defer listener.Close()
			connection, release, err := client.getConnection(ctx, listener.Addr().String())
			require.NoError(t, err)
			defer release()
			peer, err := listener.Accept(ctx)
			require.NoError(t, err)
			defer func() { require.NoError(t, peer.CloseWithError(0, "")) }()
			queryCtx, stopQuery := context.WithCancel(ctx)
			defer stopQuery()
			result := make(chan error, 1)
			query := new(dns.Msg).SetQuestion("cancel.example.", dns.TypeA)
			go func() {
				_, _, exchangeErr := client.callExternal(queryCtx, query, listener.Addr().String())
				result <- exchangeErr
			}()
			stream, err := peer.AcceptStream(ctx)
			require.NoError(t, err)
			_, err = io.ReadAll(stream)
			require.NoError(t, err)
			if stage == "response body" {
				_, err = stream.Write([]byte{0, 100})
				require.NoError(t, err)
			}
			stopQuery()
			select {
			case err = <-result:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("cancelled query is still waiting for response data")
			}
			select {
			case <-stream.Context().Done():
			case <-ctx.Done():
				t.Fatal("cancelled query kept the peer's sending direction open")
			}
			_, err = stream.Write([]byte{0})
			var reset *quic.StreamError
			require.ErrorAs(t, err, &reset)
			require.True(t, reset.Remote)
			answered := make(chan error, 1)
			go func() {
				next, exchangeErr := peer.AcceptStream(ctx)
				if exchangeErr == nil {
					var frame []byte
					frame, exchangeErr = io.ReadAll(next)
					if exchangeErr == nil {
						_, exchangeErr = next.Write(frame)
					}
					if exchangeErr == nil {
						exchangeErr = next.Close()
					}
				}
				answered <- exchangeErr
			}()
			response, _, err := client.callExternal(ctx, query, listener.Addr().String())
			require.NoError(t, err)
			require.NoError(t, <-answered)
			require.Equal(t, query.Question, response.Question)
			same, releaseSame, err := client.getConnection(ctx, listener.Addr().String())
			require.NoError(t, err)
			defer releaseSame()
			require.Same(t, connection, same)
			require.NoError(t, peer.Context().Err())
		})
	}
}
