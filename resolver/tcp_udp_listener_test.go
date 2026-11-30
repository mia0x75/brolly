package resolver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListenTCPUDPRetriesPortCollision(t *testing.T) {
	var occupied net.Listener
	var firstAddress string
	listenConfig := net.ListenConfig{Control: func(network, address string, _ syscall.RawConn) error {
		if network != "tcp4" || occupied != nil {
			return nil
		}
		firstAddress = address
		var config net.ListenConfig
		var err error
		occupied, err = config.Listen(t.Context(), network, address)
		if occupied != nil {
			t.Cleanup(func() { _ = occupied.Close() })
		}

		return err
	}}
	udp, tcp, err := listenTCPUDP(t.Context(), listenConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = udp.Close() })
	t.Cleanup(func() { _ = tcp.Close() })
	require.NotEmpty(t, firstAddress)
	require.NotEqual(t, firstAddress, udp.LocalAddr().String())
	require.Equal(t, udp.LocalAddr().String(), tcp.Addr().String())
	var config net.ListenConfig
	released, err := config.ListenPacket(t.Context(), "udp4", firstAddress)
	require.NoError(t, err, "failed pairing must release its UDP socket")
	require.NoError(t, released.Close())
}

func TestListenTCPUDPFailureClosesSockets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		network string
		err     error
		retry   bool
	}{
		{name: "UDP error", network: "udp4", err: syscall.EACCES},
		{name: "TCP error", network: "tcp4", err: syscall.EACCES},
		{name: "persistent collisions", network: "tcp4", err: syscall.EADDRINUSE, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var failedAddresses []string
			udpBinds := 0
			listenConfig := net.ListenConfig{Control: func(network, address string, _ syscall.RawConn) error {
				if network == "udp4" {
					udpBinds++
				}
				if network == tc.network {
					failedAddresses = append(failedAddresses, address)

					return tc.err
				}

				return nil
			}}
			udp, tcp, err := listenTCPUDP(t.Context(), listenConfig)
			require.ErrorIs(t, err, tc.err)
			require.Nil(t, udp)
			require.Nil(t, tcp)
			if tc.retry {
				require.Greater(t, len(failedAddresses), 1)
				require.LessOrEqual(t, len(failedAddresses), 100)
			} else {
				require.NotEmpty(t, failedAddresses)
				require.Equal(t, 1, udpBinds)
			}
			if tc.network == "tcp4" {
				var config net.ListenConfig
				for _, address := range failedAddresses {
					released, err := config.ListenPacket(t.Context(), "udp4", address)
					require.NoError(t, err, "failed pairing must release its UDP socket")
					require.NoError(t, released.Close())
				}
			}
		})
	}
}

func TestListenTCPUDPCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	udp, tcp, err := listenTCPUDP(ctx, net.ListenConfig{})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, udp)
	require.Nil(t, tcp)
}

func listenTCPUDP(ctx context.Context, listenConfig net.ListenConfig) (net.PacketConn, net.Listener, error) {
	const maxAttempts = 16
	var lastErr error
	for range maxAttempts {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		udp, err := listenConfig.ListenPacket(ctx, "udp4", "127.0.0.1:0")
		if err != nil {
			return nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			_ = udp.Close()

			return nil, nil, err
		}
		tcp, err := listenConfig.Listen(ctx, "tcp4", udp.LocalAddr().String())
		if err == nil {
			return udp, tcp, nil
		}
		_ = udp.Close()
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, nil, err
		}
		lastErr = err
	}

	return nil, nil, fmt.Errorf("listen TCP/UDP after %d attempts: %w", maxAttempts, lastErr)
}
