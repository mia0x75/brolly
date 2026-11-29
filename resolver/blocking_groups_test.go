package resolver

import (
	"strings"
	"testing"
	"time"

	"github.com/mia0x75/denyzer/config"
	"github.com/mia0x75/denyzer/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestDisableBlockingIncludesAllowlistOnlyGroups(t *testing.T) {
	for _, groups := range [][]string{nil, {"restricted"}} {
		t.Run("groups_"+strings.Join(groups, ","), func(t *testing.T) {
			cfg := config.Blocking{
				BlockType: "NXDOMAIN", BlockTTL: config.Duration(time.Minute),
				Allowlists:        map[string][]config.BytesSource{"restricted": config.NewBytesSources("allowed.example")},
				ClientGroupsBlock: map[string][]string{"default": {"restricted"}},
			}
			r, err := NewBlockingResolver(t.Context(), cfg, systemResolverBootstrap)
			require.NoError(t, err)
			defer r.status.enableTimer.Stop()
			r.Next(&NoOpResolver{})
			require.NoError(t, r.DisableBlocking(t.Context(), 0, groups))
			reply, err := r.Resolve(t.Context(), newRequest("unlisted.example.", dns.Type(dns.TypeA)))
			require.NoError(t, err)
			require.NotEqual(t, model.ResponseTypeBLOCKED, reply.RType)
		})
	}
}
