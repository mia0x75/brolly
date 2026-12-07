package resolver

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func writeBlockingConfig(tb testing.TB, path, blocking string) {
	tb.Helper()
	require.NoError(tb, os.WriteFile(path, []byte("blocking:\n"+blocking), 0o600))
}

func newReloadTestResolver(tb testing.TB, blocking string) (*ReloadableBlockingResolver, string) {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "config.yml")
	writeBlockingConfig(tb, path, blocking)
	cfg, err := config.LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
	require.NoError(tb, err)
	bootstrap, err := NewBootstrap(tb.Context(), cfg)
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, bootstrap.Close()) })
	r, err := NewReloadableBlockingResolver(tb.Context(), cfg, bootstrap)
	require.NoError(tb, err)
	r.Next(NewNoOpResolver())
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(tb, r.CloseContext(ctx))
	})

	return r, path
}

func TestBlockingReloadReplacesCompleteConfiguration(t *testing.T) {
	r, path := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        old.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	response, err := r.Resolve(t.Context(), newRequest("old.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
	writeBlockingConfig(t, path, `  denylists:
    family:
      - |
        new.example
        allowed.example
  allowlists:
    family:
      - |
        allowed.example
  clientGroupsBlock:
    default: [family]
  blockType: nxDomain
  blockTTL: 47s
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.RefreshLists(t.Context()))
	response, err = r.Resolve(t.Context(), newRequest("new.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
	require.Equal(t, dns.RcodeNameError, response.Res.Rcode)
	response, err = r.Resolve(t.Context(), newRequest("old.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.NotEqual(t, model.ResponseTypeBLOCKED, response.RType)
	response, err = r.Resolve(t.Context(), newRequest("allowed.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.NotEqual(t, model.ResponseTypeBLOCKED, response.RType)
	deny, allow := r.ListCounts()
	require.Equal(t, map[string]int{"family": 2}, deny)
	require.Equal(t, map[string]int{"family": 1}, allow)

	writeBlockingConfig(t, path, `  denylists:
    family:
      - |
        new.example
  clientGroupsBlock:
    default: [family]
  blockTTL: 47s
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.RefreshLists(t.Context()))
	response, err = r.Resolve(t.Context(), newRequest("new.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Len(t, response.Res.Answer, 1)
	require.Equal(t, uint32(47), response.Res.Answer[0].Header().Ttl)
}

func TestBlockingReloadFailureKeepsOldRules(t *testing.T) {
	r, path := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        old.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	for _, bad := range []string{
		"  clientGroupsBlock:\n    default: [missing]\n",
		"  blockType: invalid\n",
		"  denylists:\n    ads: [" + filepath.Join(t.TempDir(), "missing.txt") + "]\n  loading:\n    strategy: fast\n",
	} {
		writeBlockingConfig(t, path, bad)
		require.Error(t, r.RefreshLists(t.Context()))
		response, err := r.Resolve(t.Context(), newRequest("old.example", dns.Type(dns.TypeA)))
		require.NoError(t, err)
		require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
	}
}

func TestBlockingReloadPreservesPauseAndDeadline(t *testing.T) {
	r, path := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        old.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.DisableBlocking(t.Context(), time.Hour, nil))
	before := r.BlockingStatus().AutoEnableInSec
	writeBlockingConfig(t, path, `  denylists:
    newgroup:
      - |
        new.example
  clientGroupsBlock:
    default: [newgroup]
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.RefreshLists(t.Context()))
	status := r.BlockingStatus()
	require.False(t, status.Enabled)
	require.Contains(t, status.DisabledGroups, "newgroup")
	require.NotContains(t, status.DisabledGroups, "ads")
	require.InDelta(t, before, status.AutoEnableInSec, 1)
	response, err := r.Resolve(t.Context(), newRequest("new.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.NotEqual(t, model.ResponseTypeBLOCKED, response.RType)
	r.EnableBlocking(t.Context())
	response, err = r.Resolve(t.Context(), newRequest("new.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
}

func TestBlockingReloadReleasesPreviousGenerationWhilePaused(t *testing.T) {
	r, _ := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        old.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.DisableBlocking(t.Context(), time.Hour, nil))
	previous := weak.Make(r.current.Load().resolver)
	require.NoError(t, r.RefreshLists(t.Context()))
	runtime.GC()
	require.Nil(t, previous.Value(), "the auto-enable timer must not retain retired lists")
}

func TestBlockingReloadClearsPauseForRemovedGroups(t *testing.T) {
	r, path := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        old.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.DisableBlocking(t.Context(), time.Hour, []string{"ads"}))
	writeBlockingConfig(t, path, `  denylists:
    family:
      - |
        new.example
  clientGroupsBlock:
    default: [family]
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.RefreshLists(t.Context()))
	status := r.BlockingStatus()
	require.True(t, status.Enabled)
	require.Empty(t, status.DisabledGroups)
	require.Zero(t, status.AutoEnableInSec)
}

func TestBlockingReloadAutoEnableKeepsOriginalDeadlineAndStopsOnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _ := newReloadTestResolver(t, "  loading:\n    refreshPeriod: 0\n")
		require.NoError(t, r.DisableBlocking(t.Context(), time.Minute, nil))
		time.Sleep(30 * time.Second)
		require.NoError(t, r.RefreshLists(t.Context()))
		time.Sleep(29 * time.Second)
		require.False(t, r.BlockingStatus().Enabled)
		time.Sleep(time.Second)
		synctest.Wait()
		require.True(t, r.BlockingStatus().Enabled)
		require.NoError(t, r.DisableBlocking(t.Context(), time.Minute, nil))
		require.NoError(t, r.CloseContext(t.Context()))
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		require.False(t, r.BlockingStatus().Enabled, "shutdown must stop the auto-enable callback")
	})
}

func TestBlockingReloadDoesNotBlockQueriesDuringPreparation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		once.Do(func() { close(started) })
		select {
		case <-release:
			_, _ = fmt.Fprintln(w, "new.example")
		case <-req.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	r, path := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        old.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	writeBlockingConfig(t, path, fmt.Sprintf("  denylists:\n    ads: [%q]\n  clientGroupsBlock:\n    default: [ads]\n  loading:\n    refreshPeriod: 0\n", server.URL))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.RefreshLists(ctx) }()
	<-started
	response, err := r.Resolve(t.Context(), newRequest("old.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	response, err = r.Resolve(t.Context(), newRequest("old.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
	close(release)
	require.NoError(t, r.RefreshLists(t.Context()))
}

func TestBlockingReloadReplacesStatisticsGroups(t *testing.T) {
	r, path := newReloadTestResolver(t, `  denylists:
    old:
      - |
        old.example
  loading:
    refreshPeriod: 0
`)
	collector := NewStatsResolver(t.Context(), config.Statistics{Enable: true})
	r.publishCounts()
	require.Equal(t, map[string]int{"old": 1}, collector.Stats().Lists.Denylist)
	writeBlockingConfig(t, path, `  allowlists:
    new:
      - |
        allowed.example
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.RefreshLists(t.Context()))
	require.Empty(t, collector.Stats().Lists.Denylist)
	require.Equal(t, map[string]int{"new": 1}, collector.Stats().Lists.Allowlist)
}

func TestBlockingReloadPeriodicUsesAcceptedConfiguration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "domains.txt")
		require.NoError(t, os.WriteFile(source, []byte("old.example\n"), 0o600))
		r, path := newReloadTestResolver(t, fmt.Sprintf(`  denylists:
    ads: [%q]
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 1s
`, source))
		synctest.Wait()
		require.NoError(t, os.WriteFile(source, []byte("periodic.example\n"), 0o600))
		writeBlockingConfig(t, path, `  denylists:
    ads:
      - |
        manual.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
		time.Sleep(time.Second)
		synctest.Wait()
		response, err := r.Resolve(t.Context(), newRequest("periodic.example", dns.Type(dns.TypeA)))
		require.NoError(t, err)
		require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
		response, err = r.Resolve(t.Context(), newRequest("manual.example", dns.Type(dns.TypeA)))
		require.NoError(t, err)
		require.NotEqual(t, model.ResponseTypeBLOCKED, response.RType)
		require.NoError(t, r.RefreshLists(t.Context()))
		synctest.Wait()
		accepted := weak.Make(r.current.Load())
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Same(t, r.current.Load(), accepted.Value(), "refreshPeriod: 0 must stop periodic replacement")
		response, err = r.Resolve(t.Context(), newRequest("manual.example", dns.Type(dns.TypeA)))
		require.NoError(t, err)
		require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
	})
}

func TestBlockingReloadKeepsInflightQueryOnOneVersion(t *testing.T) {
	r, path := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        denied.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	started := make(chan struct{})
	release := make(chan struct{})
	r.Next(&reloadAnswerResolver{started: started, release: release})
	done := make(chan *model.Response, 1)
	go func() {
		response, _ := r.Resolve(t.Context(), newRequest("alias.example", dns.Type(dns.TypeA)))
		done <- response
	}()
	<-started
	writeBlockingConfig(t, path, `  denylists:
    trusted: []
  allowlists:
    trusted:
      - |
        denied.example
  clientGroupsBlock:
    default: [trusted]
  loading:
    refreshPeriod: 0
`)
	require.NoError(t, r.RefreshLists(t.Context()))
	close(release)
	response := <-done
	require.NotNil(t, response)
	require.Equal(t, model.ResponseTypeBLOCKED, response.RType, "the old query must still check its old CNAME policy")
	response, err := r.Resolve(t.Context(), newRequest("alias.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.NotEqual(t, model.ResponseTypeBLOCKED, response.RType)
}

func TestBlockingReloadUpdatesClientGroupsAndSchedules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, path := newReloadTestResolver(t, `  denylists:
    family:
      - |
        denied.example
  clientGroupsBlock:
    default: [family]
  loading:
    refreshPeriod: 0
`)
		day := time.Now().AddDate(0, 0, 1).Weekday().String()[:3]
		writeBlockingConfig(t, path, fmt.Sprintf(`  denylists:
    family:
      - |
        denied.example
  clientGroupsBlock:
    default: [family]
  schedules:
    window:
      weekdays: [%s]
  listSchedules:
    family: [window]
  loading:
    refreshPeriod: 0
`, day))
		require.NoError(t, r.RefreshLists(t.Context()))
		response, err := r.Resolve(t.Context(), newRequest("denied.example", dns.Type(dns.TypeA)))
		require.NoError(t, err)
		require.NotEqual(t, model.ResponseTypeBLOCKED, response.RType)
		time.Sleep(24 * time.Hour)
		response, err = r.Resolve(t.Context(), newRequest("denied.example", dns.Type(dns.TypeA)))
		require.NoError(t, err)
		require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
		writeBlockingConfig(t, path, `  denylists:
    family:
      - |
        denied.example
  clientGroupsBlock:
    "192.0.2.5": [family]
  loading:
    refreshPeriod: 0
`)
		require.NoError(t, r.RefreshLists(t.Context()))
		response, err = r.Resolve(t.Context(), newRequestWithClient("denied.example", dns.Type(dns.TypeA), "192.0.2.5"))
		require.NoError(t, err)
		require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
		response, err = r.Resolve(t.Context(), newRequestWithClient("denied.example", dns.Type(dns.TypeA), "192.0.2.6"))
		require.NoError(t, err)
		require.NotEqual(t, model.ResponseTypeBLOCKED, response.RType)
	})
}

func TestBlockingReloadSerializesConcurrentControlsAndQueries(t *testing.T) {
	r, _ := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        denied.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
`)
	var workers sync.WaitGroup
	errs := make(chan error, 3)
	workers.Go(func() {
		for range 20 {
			if err := r.RefreshLists(t.Context()); err != nil {
				errs <- err

				return
			}
		}
	})
	workers.Go(func() {
		for range 100 {
			if err := r.DisableBlocking(t.Context(), time.Minute, []string{"ads"}); err != nil {
				errs <- err

				return
			}
			r.EnableBlocking(t.Context())
		}
	})
	workers.Go(func() {
		for range 100 {
			if _, err := r.Resolve(t.Context(), newRequest("denied.example", dns.Type(dns.TypeA))); err != nil {
				errs <- err

				return
			}
			_ = r.BlockingStatus()
			_, _ = r.ListCounts()
		}
	})
	workers.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestBlockingReloadCloseCancelsFastStartup(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		once.Do(func() { close(started) })
		<-req.Context().Done()
	}))
	t.Cleanup(server.Close)
	r, _ := newReloadTestResolver(t, fmt.Sprintf(`  denylists:
    ads: [%q]
  clientGroupsBlock:
    default: [ads]
  loading:
    strategy: fast
    refreshPeriod: 0
`, server.URL))
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, r.CloseContext(ctx))
	require.ErrorIs(t, r.RefreshLists(t.Context()), context.Canceled)
}

type reloadAnswerResolver struct {
	typed

	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *reloadAnswerResolver) IsEnabled() bool { return true }

func (r *reloadAnswerResolver) LogConfig(*slog.Logger) {}

func (r *reloadAnswerResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	r.once.Do(func() { close(r.started) })
	select {
	case <-r.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	msg := new(dns.Msg)
	msg.SetReply(request.Req)
	msg.Answer = []dns.RR{&dns.CNAME{
		Hdr:    dns.RR_Header{Name: "alias.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 60},
		Target: "denied.example.",
	}}

	return &model.Response{Res: msg, RType: model.ResponseTypeRESOLVED}, nil
}
