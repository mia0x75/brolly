package resolver

import (
	"strconv"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestCachingResolverDefaultCapacity(t *testing.T) {
	const defaultCapacity = 4096
	for _, tc := range []struct {
		name      string
		yaml      string
		want      int
		unlimited bool
	}{
		{name: "omitted", yaml: "{}", want: defaultCapacity},
		{name: "explicit unlimited", yaml: "maxItemsCount: 0", want: defaultCapacity + 1, unlimited: true},
		{name: "explicit capacity", yaml: "maxItemsCount: 2", want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.WithDefaults[config.Caching]()
			require.NoError(t, err)
			require.NoError(t, yaml.UnmarshalStrict([]byte(tc.yaml), &cfg))
			resolver, err := NewCachingResolver(t.Context(), cfg, config.DNSSEC{})
			require.NoError(t, err)
			data := cachedAnswer{wire: []byte("answer")}
			for i := range defaultCapacity + 1 {
				resolver.resultCache.Put(strconv.Itoa(i), &data, 68*365*24*time.Hour)
			}
			require.Equal(t, tc.want, resolver.EntryCount())
			latest, _ := resolver.resultCache.Get(strconv.Itoa(defaultCapacity))
			require.NotNil(t, latest)
			oldest, _ := resolver.resultCache.Get("0")
			if tc.unlimited {
				require.NotNil(t, oldest)
			} else {
				require.Nil(t, oldest)
			}
		})
	}
}
