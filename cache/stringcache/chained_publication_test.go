package stringcache_test

import (
	"sync"
	"testing"
	"time"

	"github.com/mia0x75/denyzer/cache/stringcache"
	"github.com/stretchr/testify/require"
)

type pausedCache struct {
	stringcache.GroupedStringCache

	published chan struct{}
	release   chan struct{}
}

type pausedFactory struct {
	stringcache.GroupFactory

	cache *pausedCache
}

func (c *pausedCache) Refresh(group string) stringcache.GroupFactory {
	return &pausedFactory{GroupFactory: c.GroupedStringCache.Refresh(group), cache: c}
}

func (f *pausedFactory) Finish() {
	f.GroupFactory.Finish()
	if f.cache.published != nil {
		close(f.cache.published)
		<-f.cache.release
	}
}

func TestChainedRefreshPublishesAllRuleKindsTogether(t *testing.T) {
	regex := &pausedCache{GroupedStringCache: stringcache.NewInMemoryGroupedRegexCache()}
	chain := stringcache.NewChainedGroupedCache(regex, stringcache.NewInMemoryGroupedStringCache())
	old := chain.Refresh("ads")
	require.True(t, old.AddEntry(`/^blocked\.example$/`))
	old.Finish()
	regex.published, regex.release = make(chan struct{}), make(chan struct{})
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(regex.release) }) })
	next := chain.Refresh("ads")
	require.True(t, next.AddEntry("blocked.example"))
	done := make(chan struct{})
	go func() {
		next.Finish()
		close(done)
	}()
	<-regex.published
	lookup := make(chan map[string]string, 1)
	go func() { lookup <- chain.Contains("blocked.example", []string{"ads"}) }()
	completed := false
	select {
	case match := <-lookup:
		completed = true
		require.NotEmpty(t, match, "lookup observed partially published caches")
	case <-time.After(50 * time.Millisecond):
	}
	release.Do(func() { close(regex.release) })
	<-done
	if !completed {
		require.NotEmpty(t, <-lookup)
	}
	require.NotEmpty(t, chain.Contains("blocked.example", []string{"ads"}))
}
