//go:build integration

package server

import (
	"net"
	"testing"
	"time"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestClientQueryMaxEDNSResponseCanBeSentOverIPv4(t *testing.T) {
	query := new(dns.Msg).SetQuestion("large.example.", dns.TypeTXT)
	query.SetEdns0(65535, false)
	response := largeClientResponse(query)
	newClientQuery(&model.Request{Req: query, Protocol: model.RequestProtocolUDP}).normalizeResponse(response)
	wire, err := response.Pack()
	require.NoError(t, err)
	conn, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = conn.WriteTo(wire, conn.LocalAddr())
	require.NoError(t, err, "normalized DNS response must fit in an IPv4 UDP datagram")
	buf := make([]byte, dns.MaxMsgSize)
	n, _, err := conn.ReadFrom(buf)
	require.NoError(t, err)
	received := new(dns.Msg)
	require.NoError(t, received.Unpack(buf[:n]))
	require.Equal(t, query.Id, received.Id)
	require.True(t, received.Truncated, "client needs TC to retry the full response over TCP")
}
