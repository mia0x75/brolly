package resolver

import (
	"context"
	"errors"
	"net"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestPlainDNSExchangePrivateIDs(t *testing.T) {
	const clientID = 0x4242

	for _, network := range []string{transportUDP, transportTCP} {
		t.Run(network, func(t *testing.T) {
			ids := make(chan uint16, 2)
			addr := startIDExchangeServer(t, network, func(w dns.ResponseWriter, req *dns.Msg) {
				ids <- req.Id
				resp := new(dns.Msg).SetReply(req)
				resp.Rcode = dns.RcodeServerFailure
				_ = w.WriteMsg(resp)
			})
			msg := new(dns.Msg).SetQuestion("example.com.", dns.TypeA)
			msg.Id = clientID
			msg.SetEdns0(upstreamUDPBufferFloor, true)
			original := msg.Copy()
			var next atomic.Uint32
			previous := dns.Id
			dns.Id = func() uint16 { return uint16(next.Add(1)) }
			t.Cleanup(func() { dns.Id = previous })

			client := &dns.Client{Net: network, Timeout: time.Second}
			upstream := new(dnsUpstreamClient)
			for want := uint16(1); want <= 2; want++ {
				resp, _, err := upstream.exchange(t.Context(), client, msg, addr)
				var failure *UpstreamServerError
				if !errors.As(err, &failure) {
					t.Fatalf("exchange error = %v, want upstream SERVFAIL", err)
				}
				if got := <-ids; got != want {
					t.Errorf("wire ID = %d, want independently generated ID %d", got, want)
				}
				if resp == nil || resp.Id != clientID || failure.Msg.Id != clientID {
					t.Errorf("response ID was not restored: response=%v error=%v", resp, failure)
				}
				if !reflect.DeepEqual(msg.Copy(), original) {
					t.Fatal("exchange mutated the caller's message")
				}
			}
		})
	}
}

func TestPlainDNSExchangeSharedRequest(t *testing.T) {
	const queries = 8
	ids := make(chan uint16, queries)
	addr := startIDExchangeServer(t, transportUDP, func(w dns.ResponseWriter, req *dns.Msg) {
		ids <- req.Id
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	msg := new(dns.Msg).SetQuestion("example.com.", dns.TypeA)
	msg.Id = 0x4242
	msg.SetEdns0(upstreamUDPBufferFloor, true)
	original := msg.Copy()
	var next atomic.Uint32
	previous := dns.Id
	dns.Id = func() uint16 { return uint16(next.Add(1)) }
	t.Cleanup(func() { dns.Id = previous })
	errs := make(chan error, queries)
	client := &dns.Client{Net: transportUDP, Timeout: time.Second}
	upstream := new(dnsUpstreamClient)
	for range queries {
		go func() {
			resp, _, err := upstream.exchange(t.Context(), client, msg, addr)
			if err == nil && resp.Id != 0x4242 {
				err = errors.New("response ID was not restored")
			}
			errs <- err
		}()
	}
	for range queries {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	seen := make(map[uint16]bool, queries)
	for range queries {
		id := <-ids
		if id < 1 || id > queries || seen[id] {
			t.Errorf("wire ID %d was not independently generated", id)
		}
		seen[id] = true
	}
	if !reflect.DeepEqual(msg.Copy(), original) {
		t.Fatal("concurrent exchanges mutated the shared message")
	}
}

func TestPlainDNSExchangeIgnoresClientIDReply(t *testing.T) {
	const clientID = 0x4242
	addr := startIDExchangeServer(t, transportUDP, func(w dns.ResponseWriter, req *dns.Msg) {
		resp := new(dns.Msg).SetReply(req)
		resp.Id = clientID
		resp.Rcode = dns.RcodeNameError
		_ = w.WriteMsg(resp)
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	msg := new(dns.Msg).SetQuestion("example.com.", dns.TypeA)
	msg.Id = clientID
	previous := dns.Id
	dns.Id = func() uint16 { return 1 }
	t.Cleanup(func() { dns.Id = previous })
	resp, _, err := new(dnsUpstreamClient).exchange(t.Context(),
		&dns.Client{Net: transportUDP, Timeout: time.Second}, msg, addr)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Id != clientID || resp.Rcode != dns.RcodeSuccess {
		t.Errorf("accepted a reply carrying the client ID instead of the private wire ID: %v", resp)
	}
}

func startIDExchangeServer(t *testing.T, network string, handler dns.HandlerFunc) string {
	t.Helper()
	started := make(chan struct{})
	server := &dns.Server{Handler: handler, NotifyStartedFunc: func() { close(started) }}
	lc := net.ListenConfig{}
	var addr string
	if network == transportUDP {
		conn, err := lc.ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server.PacketConn = conn
		addr = conn.LocalAddr().String()
	} else {
		listener, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server.Listener = listener
		addr = listener.Addr().String()
	}
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	<-started
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := server.ShutdownContext(ctx); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	return addr
}
