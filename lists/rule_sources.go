package lists

import (
	"hash/maphash"
	"maps"
	"slices"
	"strings"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
)

type listEntry struct {
	host   string
	source int
}

type ruleOrigin struct {
	label  string
	hashes []uint64
	seed   maphash.Seed
}

func (b *ListCache) newOrigins(group string, sources []config.BytesSource) []ruleOrigin {
	origins := make([]ruleOrigin, len(sources))
	seed := maphash.MakeSeed()
	for i, source := range sources {
		label := source.String()
		switch source.Type {
		case config.BytesSourceTypeText:
			label = "inline"
		case config.BytesSourceTypeFile:
			// Startup may read a remote list from its cached file.
			for _, original := range b.groupSources[group] {
				if original.Type == config.BytesSourceTypeHttp &&
					source.From == cacheFilePath(b.cfg.Downloads.CachePath, original.From, original.Proxy) {
					label = original.String()

					break
				}
			}
		case config.BytesSourceTypeHttp:
		}
		origins[i] = ruleOrigin{label: label, seed: seed}
	}

	return origins
}

func ruleKind(rule string) string {
	switch {
	case len(rule) >= 2 && strings.HasPrefix(rule, "/") && strings.HasSuffix(rule, "/"):
		return "regex"
	case strings.HasPrefix(rule, "*."):
		return "wildcard"
	default:
		return "exact"
	}
}

func (o ruleOrigin) hash(rule string) uint64 {
	if ruleKind(rule) == "regex" {
		rule = "/" + strings.TrimSpace(rule[1:len(rule)-1]) + "/"
	} else {
		rule = strings.ToLower(rule)
	}

	return maphash.String(o.seed, rule)
}

// Explain takes the same publication snapshot for matching and source lookup.
// Ordinary DNS requests use Match and never wait for the diagnostic index.
func (b *ListCache) Explain(value string, groups []string) (map[string]string, []model.RuleMatch) {
	b.publication.RLock()
	defer b.publication.RUnlock()
	matches := b.Match(value, groups)
	var details []model.RuleMatch
	for _, group := range slices.Sorted(maps.Keys(matches)) {
		rule := matches[group]
		loaded, _ := b.ruleOrigins.Load(group)
		origins, _ := loaded.([]ruleOrigin)
		for _, origin := range origins {
			if len(origins) > 1 {
				if _, ok := slices.BinarySearch(origin.hashes, origin.hash(rule)); !ok {
					continue
				}
			}
			details = append(details, model.RuleMatch{
				ListType: b.listType.String(), Group: group,
				Rule: rule, RuleType: ruleKind(rule), Source: origin.label,
			})
		}
	}

	return matches, details
}
