package resolver

import "github.com/mia0x75/brolly/helpertest/dnstest"

type MockUDPUpstreamServer = dnstest.MockUDPUpstreamServer

func NewMockUDPUpstreamServer() *MockUDPUpstreamServer {
	return dnstest.NewMockUDPUpstreamServer()
}
