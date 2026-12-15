package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"time"
)

const (
	socksAddressIPv4     = 1
	socksAddressDomain   = 3
	socksAddressIPv6     = 4
	socksUDPHeaderSize   = 3
	socksMaxHeaderSize   = 262
	maxUDPPayload        = 65535 - 8 // UDP length includes its eight-byte header.
	socksIPv4AddressSize = 4
	socksIPv6AddressSize = 16
)

type socksPacketConn struct {
	net.PacketConn

	relay   *net.UDPAddr
	control net.Conn
}

func (c *socksPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	buffer := make([]byte, min(len(p), maxUDPPayload)+socksMaxHeaderSize)
	for {
		n, addr, err := c.PacketConn.ReadFrom(buffer)
		if err != nil {
			return 0, nil, err
		}
		if !sameUDPAddr(addr, c.relay) || n < 4 || buffer[0] != 0 || buffer[1] != 0 || buffer[2] != 0 {
			continue
		}
		remote, offset, err := parseSocksUDPAddr(buffer[:n], socksUDPHeaderSize)
		if err != nil {
			continue
		}
		if offset > n {
			continue
		}

		return copy(p, buffer[offset:n]), remote, nil
	}
}

func (c *socksPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	target, err := encodeSocksUDPAddr(addr)
	if err != nil {
		return 0, err
	}
	if len(p) > maxUDPPayload-socksUDPHeaderSize-len(target) {
		return 0, errors.New("SOCKS5 datagram exceeds UDP payload limit")
	}
	packet := slices.Concat([]byte{0, 0, 0}, target, p)
	n, err := c.PacketConn.WriteTo(packet, c.relay)
	if err != nil {
		return 0, err
	}
	if n != len(packet) {
		return 0, io.ErrShortWrite
	}

	return len(p), nil
}

func (c *socksPacketConn) Close() error {
	udpErr := c.PacketConn.Close()
	controlErr := c.control.Close()
	if udpErr != nil {
		return udpErr
	}

	return controlErr
}

type connectedPacketConn struct {
	net.PacketConn

	remote net.Addr
}

func (c *connectedPacketConn) Read(p []byte) (int, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(p)
		if err != nil || sameUDPAddr(addr, c.remote) {
			return n, err
		}
	}
}

func (c *connectedPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := c.Read(p)

	return n, c.remote, err
}

func (c *connectedPacketConn) Write(p []byte) (int, error) {
	return c.PacketConn.WriteTo(p, c.remote)
}

func (c *connectedPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return c.Write(p)
}

func (c *connectedPacketConn) RemoteAddr() net.Addr { return c.remote }

func (c *connectedPacketConn) SetDeadline(deadline time.Time) error {
	return c.PacketConn.SetDeadline(deadline)
}

func (c *connectedPacketConn) SetReadDeadline(deadline time.Time) error {
	return c.PacketConn.SetReadDeadline(deadline)
}

func (c *connectedPacketConn) SetWriteDeadline(deadline time.Time) error {
	return c.PacketConn.SetWriteDeadline(deadline)
}

func ConnectPacketConn(conn net.PacketConn, address string) (net.Conn, error) {
	remote, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		_ = conn.Close()

		return nil, err
	}

	return &connectedPacketConn{PacketConn: conn, remote: remote}, nil
}

func sameUDPAddr(first, second net.Addr) bool {
	a, ok := first.(*net.UDPAddr)
	if !ok {
		return first.String() == second.String()
	}
	b, ok := second.(*net.UDPAddr)

	return ok && a.Port == b.Port && a.IP.Equal(b.IP)
}

func encodeSocksUDPAddr(addr net.Addr) ([]byte, error) {
	udp, ok := addr.(*net.UDPAddr)
	if !ok {
		return nil, fmt.Errorf("SOCKS5 UDP requires UDP address, got %T", addr)
	}
	if udp.Port < 0 || udp.Port > 65535 {
		return nil, fmt.Errorf("SOCKS5 UDP port is out of range: %d", udp.Port)
	}
	port := make([]byte, 2)
	binary.BigEndian.PutUint16(port, uint16(udp.Port))
	if ip := udp.IP.To4(); ip != nil {
		return append(append([]byte{socksAddressIPv4}, ip...), port...), nil
	}
	if ip := udp.IP.To16(); ip != nil {
		return append(append([]byte{socksAddressIPv6}, ip...), port...), nil
	}

	return nil, errors.New("SOCKS5 UDP address must contain an IP address")
}

func parseSocksUDPAddr(packet []byte, offset int) (net.Addr, int, error) {
	if offset >= len(packet) {
		return nil, 0, errors.New("missing SOCKS5 address type")
	}
	typeByte := packet[offset]
	offset++
	var host string
	switch typeByte {
	case socksAddressIPv4:
		if len(packet) < offset+4 {
			return nil, 0, errors.New("short SOCKS5 IPv4 address")
		}
		host = net.IP(packet[offset : offset+4]).String()
		offset += 4
	case socksAddressIPv6:
		if len(packet) < offset+16 {
			return nil, 0, errors.New("short SOCKS5 IPv6 address")
		}
		host = net.IP(packet[offset : offset+16]).String()
		offset += 16
	case socksAddressDomain:
		if len(packet) <= offset || len(packet) < offset+1+int(packet[offset]) {
			return nil, 0, errors.New("short SOCKS5 domain address")
		}
		size := int(packet[offset])
		offset++
		host = string(packet[offset : offset+size])
		offset += size
	default:
		return nil, 0, errors.New("unsupported SOCKS5 address type")
	}
	if len(packet) < offset+2 {
		return nil, 0, errors.New("short SOCKS5 port")
	}
	port := binary.BigEndian.Uint16(packet[offset : offset+2])

	return &net.UDPAddr{IP: net.ParseIP(host), Port: int(port), Zone: ""}, offset + 2, nil
}

func readSocksAddress(ctx context.Context, reader io.Reader) (*net.UDPAddr, error) {
	var header [4]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	if header[0] != socksVersion || header[1] != 0 {
		return nil, fmt.Errorf("SOCKS5 UDP ASSOCIATE failed with reply %d", header[1])
	}
	address := []byte{header[3]}
	readOffset := 1
	switch header[3] {
	case socksAddressIPv4:
		address = append(address, make([]byte, socksIPv4AddressSize)...)
	case socksAddressIPv6:
		address = append(address, make([]byte, socksIPv6AddressSize)...)
	case socksAddressDomain:
		var size [1]byte
		if _, err := io.ReadFull(reader, size[:]); err != nil {
			return nil, err
		}
		address = append(address, size[0])
		address = append(address, make([]byte, int(size[0]))...)
		readOffset++
	default:
		return nil, errors.New("unsupported SOCKS5 relay address type")
	}
	address = append(address, make([]byte, 2)...)
	if _, err := io.ReadFull(reader, address[readOffset:]); err != nil {
		return nil, err
	}
	addr, offset, err := parseSocksUDPAddr(address, 0)
	if err != nil {
		return nil, err
	}
	if offset != len(address) {
		return nil, errors.New("invalid SOCKS5 relay address")
	}
	udp, ok := addr.(*net.UDPAddr)
	if !ok {
		return nil, errors.New("invalid SOCKS5 relay address type")
	}
	if header[3] == socksAddressDomain {
		if err := resolveSocksRelayDomain(ctx, udp, address); err != nil {
			return nil, err
		}
	}

	return udp, nil
}

func resolveSocksRelayDomain(ctx context.Context, relay *net.UDPAddr, address []byte) error {
	host := string(address[2 : len(address)-2])
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("resolve SOCKS5 relay address: %w", err)
	}
	if len(ips) == 0 {
		return errors.New("SOCKS5 relay address has no IPs")
	}
	relay.IP = ips[0].IP

	return nil
}
