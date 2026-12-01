package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrefetchWaiterCancellationPreservesSharedReload(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var reloads atomic.Int32
	deadlines := make(chan time.Time, 1)
	c := NewPrefetchingCache[string](t.Context(), Options{}, PrefetchingOptions[string]{
		PrefetchExpires: time.Minute,
		ReloadFn: func(ctx context.Context, _ string) (*string, time.Duration) {
			deadline, _ := ctx.Deadline()
			deadlines <- deadline
			reloads.Add(1)
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, 0
			}
			value := "fresh"

			return &value, time.Minute
		},
	})
	defer c.Stop()
	value := "old"
	c.Put("hot", &value, time.Minute)
	_, _ = c.Get("hot")
	c.Del("hot")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelled := make(chan *string, 1)
	go func() { got, _ := c.GetContext(ctx, "hot"); cancelled <- got }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("shared reload did not start")
	}
	require.WithinDuration(t, time.Now().Add(30*time.Second), <-deadlines, time.Second)
	live := make(chan *string, 1)
	go func() { got, _ := c.GetContext(t.Context(), "hot"); live <- got }()
	cancel()
	select {
	case got := <-cancelled:
		require.Nil(t, got)
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter is still blocked")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case got := <-live:
		require.NotNil(t, got)
		require.Equal(t, "fresh", *got)
	case <-time.After(time.Second):
		t.Fatal("live waiter did not receive the shared reload")
	}
	require.EqualValues(t, 1, reloads.Load())
	_, _ = c.GetContext(ctx, "another")
	require.EqualValues(t, 1, reloads.Load())
}

func TestPrefetchReloadStopsWithCache(t *testing.T) {
	started := make(chan struct{})
	c := NewPrefetchingCache[string](t.Context(), Options{}, PrefetchingOptions[string]{
		PrefetchExpires: time.Minute,
		ReloadFn: func(ctx context.Context, _ string) (*string, time.Duration) {
			close(started)
			<-ctx.Done()

			return nil, 0
		},
	})
	defer c.Stop()
	value := "old"
	c.Put("hot", &value, time.Minute)
	_, _ = c.Get("hot")
	c.Del("hot")
	done := make(chan struct{})
	go func() { defer close(done); _, _ = c.GetContext(t.Context(), "hot") }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("reload did not start")
	}
	c.Stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cache shutdown did not cancel shared reload")
	}
}
