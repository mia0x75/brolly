package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRewriteUsesMostSpecificSuffix(t *testing.T) {
	rules := map[string]string{"example": "broad.test", "office.example": "specific.test"}
	for _, domain := range []string{"host.office.example", "HOST.OFFICE.EXAMPLE"} {
		for range 1000 {
			name, rule := rewriteDomain(domain, rules)
			require.Equal(t, "host.specific.test", name)
			require.Equal(t, "office.example", rule)
		}
	}
	name, rule := rewriteDomain("example", rules)
	require.Equal(t, "example", name)
	require.Empty(t, rule)
	name, rule = rewriteDomain("unrelated.test", rules)
	require.Equal(t, "unrelated.test", name)
	require.Empty(t, rule)
}
