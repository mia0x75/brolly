package resolver

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestBootstrapDialFallsBackAfterTimeout(t *testing.T) {
	for _, deadline := range []bool{true, false} {
		name := "without deadline"
		if deadline {
			name = "with deadline"
		}

		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				if deadline {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, time.Second)
					defer stop()
				} else {
					timer := time.AfterFunc(2*time.Second, cancel)
					defer timer.Stop()
				}

				m := NewMockChainedResolver(t)
				m.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
					func(_ context.Context, req *model.Request) (*model.Response, error) {
						reply := new(dns.Msg).SetReply(req.Req)
						reply.Answer = []dns.RR{
							&dns.A{A: net.ParseIP("192.0.2.1")},
							&dns.A{A: net.ParseIP("192.0.2.2")},
						}

						return &model.Response{Res: reply}, nil
					},
				).Once()

				var dialed []string
				cfg := &bootstrapConfig{connectIPVersion: config.IPVersionV4, timeout: config.Duration(time.Second)}
				b := &Bootstrap{resolver: m, configurable: withConfig(cfg), typed: withType("bootstrap")}
				b.dialer = funcDialer{fn: func(ctx context.Context, _, addr string) (net.Conn, error) {
					dialed = append(dialed, addr)
					if len(dialed) == 1 {
						<-ctx.Done()

						return nil, ctx.Err()
					}
					if err := ctx.Err(); err != nil {
						return nil, err
					}

					return aMockConn, nil
				}}

				conn, err := b.NewHTTPTransport().DialContext(ctx, "tcp", "bootstrap.example:443")
				require.NoError(t, err)
				require.Same(t, aMockConn, conn)
				require.NoError(t, ctx.Err())
				require.Len(t, dialed, 2)
				require.NotEqual(t, dialed[0], dialed[1])
			})
		})
	}
}

func TestBootstrapDialTimeoutPreservesDeadlineAndErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMockChainedResolver(t)
		m.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req *model.Request) (*model.Response, error) {
				reply := new(dns.Msg).SetReply(req.Req)
				reply.Answer = []dns.RR{
					&dns.A{A: net.ParseIP("192.0.2.1")},
					&dns.A{A: net.ParseIP("192.0.2.2")},
					&dns.A{A: net.ParseIP("192.0.2.3")},
				}

				return &model.Response{Res: reply}, nil
			},
		).Once()

		cfg := &bootstrapConfig{connectIPVersion: config.IPVersionV4, timeout: config.Duration(time.Second)}
		b := &Bootstrap{resolver: m, configurable: withConfig(cfg), typed: withType("bootstrap")}
		var dialed []string
		b.dialer = funcDialer{fn: func(ctx context.Context, _, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			<-ctx.Done()

			return nil, ctx.Err()
		}}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		conn, err := b.NewHTTPTransport().DialContext(ctx, "tcp", "bootstrap.example:443")
		require.Nil(t, conn)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, time.Second, time.Since(start))
		require.ElementsMatch(t, []string{"192.0.2.1:443", "192.0.2.2:443", "192.0.2.3:443"}, dialed)
		for _, addr := range dialed {
			require.ErrorContains(t, err, addr)
		}
	})
}
