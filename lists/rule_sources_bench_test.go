package lists

import (
	"fmt"
	"hash/maphash"
	"slices"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/config"
)

func BenchmarkListCacheRuleSources(b *testing.B) {
	const entries = 50_000
	all := new(strings.Builder)
	first := new(strings.Builder)
	second := new(strings.Builder)
	for i := range entries {
		line := fmt.Sprintf("rule-%06d.example\n", i)
		all.WriteString(line)
		if i%2 == 0 {
			first.WriteString(line)
		} else {
			second.WriteString(line)
		}
	}
	for _, tc := range []struct {
		name    string
		sources []config.BytesSource
	}{
		{name: "one-source", sources: []config.BytesSource{{Type: config.BytesSourceTypeText, From: all.String()}}},
		{name: "two-sources", sources: []config.BytesSource{
			{Type: config.BytesSourceTypeText, From: first.String()},
			{Type: config.BytesSourceTypeText, From: second.String()},
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(entries, "rules")
			for b.Loop() {
				list := newListCache(ListCacheTypeDenylist, config.SourceLoading{},
					map[string][]config.BytesSource{"ads": tc.sources}, nil)
				if err := list.createCacheForGroup(b.Context(), nil, "ads", tc.sources); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRuleOriginIndex(b *testing.B) {
	const entries = 50_000
	rules := make([]string, entries)
	for i := range rules {
		rules[i] = fmt.Sprintf("rule-%06d.example", i)
	}
	seed := maphash.MakeSeed()
	b.ReportAllocs()
	b.ReportMetric(entries, "rules")
	for b.Loop() {
		origins := []ruleOrigin{{seed: seed}, {seed: seed}}
		for i, rule := range rules {
			origin := &origins[i%len(origins)]
			origin.hashes = append(origin.hashes, origin.hash(rule))
		}
		for i := range origins {
			slices.Sort(origins[i].hashes)
		}
	}
}
