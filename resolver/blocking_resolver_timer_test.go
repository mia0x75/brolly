package resolver

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/denyzer/config"
	"github.com/stretchr/testify/require"
)

func TestBlockingResolverStaleEnableTimer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration time.Duration
		manual   bool
	}{
		{name: "renewed pause", duration: time.Hour},
		{name: "permanent pause"},
		{name: "manual enable then pause", duration: time.Hour, manual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := config.Blocking{Denylists: map[string][]config.BytesSource{"renewed": nil}}
				r := &BlockingResolver{
					configurable: withConfig(&cfg),
					status:       &status{enabled: true, enableTimer: time.NewTimer(time.Hour)},
				}
				require.NoError(t, r.DisableBlocking(t.Context(), time.Minute, []string{"default"}))
				oldTimer := r.status.enableTimer
				if tc.manual {
					r.EnableBlocking(t.Context())
				}

				require.NoError(t, r.DisableBlocking(t.Context(), tc.duration, []string{"renewed"}))
				// Requeue the old callback under the status lock to model an expiry
				// that Stop could not cancel because its callback was already scheduled.
				r.status.lock.Lock()
				oldTimer.Reset(0)
				r.status.lock.Unlock()
				synctest.Wait()

				got := r.BlockingStatus()
				require.False(t, got.Enabled)
				require.Equal(t, []string{"renewed"}, got.DisabledGroups)
				if tc.duration == 0 {
					require.Zero(t, got.AutoEnableInSec)
				} else {
					require.Equal(t, int(time.Hour.Seconds()), got.AutoEnableInSec)
					time.Sleep(tc.duration)
					synctest.Wait()
					require.True(t, r.BlockingStatus().Enabled)
				}

				r.EnableBlocking(t.Context())
			})
		})
	}
}
