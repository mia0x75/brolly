package resolver

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestConnPoolRetiredAddressExpires(t *testing.T) {
	addr := startIDExchangeServer(t, transportTCP, func(w dns.ResponseWriter, req *dns.Msg) {
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	pool := newConnPool(&dns.Client{Net: transportTCP}, 2, 30*time.Millisecond, time.Second)
	t.Cleanup(func() { _ = pool.Close() })
	if _, _, err := pool.exchange(t.Context(), new(dns.Msg).SetQuestion("example.com.", dns.TypeA), addr); err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	conn := pool.conns[addr][0]
	pool.mu.Unlock()
	select {
	case <-conn.done:
	case <-time.After(time.Second):
		t.Fatal("retired address stayed open without another pool lookup")
	}
	pool.mu.Lock()
	_, stale := pool.pick("new-address")
	_, retained := pool.conns[addr]
	pool.mu.Unlock()
	for _, conn := range stale {
		_ = conn.close(net.ErrClosed)
	}
	if retained {
		t.Error("pool lookup retained a closed retired address")
	}
}

func TestConnPoolIdleDeadlinePreservesUnansweredQuery(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var released sync.Once
	defer released.Do(func() { close(release) })
	addr := startIDExchangeServer(t, transportTCP, func(w dns.ResponseWriter, req *dns.Msg) {
		close(entered)
		<-release
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	pool := newConnPool(&dns.Client{Net: transportTCP}, 2, 30*time.Millisecond, time.Second)
	t.Cleanup(func() { _ = pool.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	errs := make(chan error, 1)
	go func() {
		_, _, err := pool.exchange(ctx, new(dns.Msg).SetQuestion("example.com.", dns.TypeA), addr)
		errs <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	pool.mu.Lock()
	conn := pool.conns[addr][0]
	pool.mu.Unlock()
	select {
	case <-conn.done:
		t.Error("idle deadline closed an unanswered query")
	case <-time.After(90 * time.Millisecond):
	}
	released.Do(func() { close(release) })
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.done:
	case <-ctx.Done():
		t.Fatal("completed query did not return to idle expiration")
	}
}
