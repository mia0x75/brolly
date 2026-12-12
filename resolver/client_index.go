package resolver

import (
	"net"
	"path/filepath"
	"sort"
	"strings"
)

// clientIndex classifies immutable client settings once, avoiding IP/CIDR parsing
// and identifier normalization on the query path. It does not resolve FQDNs.
type clientIndex[T any] struct {
	byID  map[string]T
	cidrs []clientCIDR[T]
	fqdns []clientFQDN[T]
	names []clientNameGlob[T]
}

type clientCIDR[T any] struct {
	identifier string
	ipNet      *net.IPNet
	value      T
}

type clientFQDN[T any] struct {
	identifier string
	value      T
}

type clientNameGlob[T any] struct {
	pattern string
	value   T
}

// isClientNameGlob reports whether a client identifier needs filepath.Match.
func isClientNameGlob(identifier string) bool {
	return strings.ContainsAny(identifier, `*?[\`)
}

// newClientIndex takes ownership of byID, whose keys are lowercased single identifiers.
func newClientIndex[T any](byID map[string]T) clientIndex[T] {
	idx := clientIndex[T]{byID: byID}
	for id, value := range byID {
		if isClientNameGlob(id) {
			idx.names = append(idx.names, clientNameGlob[T]{pattern: id, value: value})
			delete(byID, id)

			continue
		}
		if net.ParseIP(id) != nil {
			continue
		}
		if _, ipNet, err := net.ParseCIDR(id); err == nil {
			idx.cidrs = append(idx.cidrs, clientCIDR[T]{identifier: id, ipNet: ipNet, value: value})

			continue
		}
		// Literal addresses and networks never need DNS refreshes.
		if isFQDN(id) {
			idx.fqdns = append(idx.fqdns, clientFQDN[T]{identifier: id, value: value})
		}
	}

	// Stable identifier order makes equal-precedence matches deterministic.
	sort.Slice(idx.names, func(i, j int) bool { return idx.names[i].pattern < idx.names[j].pattern })
	sort.Slice(idx.cidrs, func(i, j int) bool { return idx.cidrs[i].identifier < idx.cidrs[j].identifier })
	sort.Slice(idx.fqdns, func(i, j int) bool { return idx.fqdns[i].identifier < idx.fqdns[j].identifier })

	return idx
}

// forEachMatch yields every name, IP and CIDR match, preserving blocking's additive rules.
func (idx *clientIndex[T]) forEachMatch(clientNames []string, clientIP net.IP, fn func(T)) {
	for _, name := range clientNames {
		lowerName := strings.ToLower(name)
		if value, found := idx.byID[lowerName]; found {
			fn(value)
		}
		for _, glob := range idx.names {
			if matched, _ := filepath.Match(glob.pattern, lowerName); matched {
				fn(glob.value)
			}
		}
	}
	if value, found := idx.byID[clientIP.String()]; found {
		fn(value)
	}
	for _, cidr := range idx.cidrs {
		if cidr.ipNet.Contains(clientIP) {
			fn(cidr.value)
		}
	}
}

// matchesAny stops at the first name, IP or network match.
func (idx *clientIndex[T]) matchesAny(clientNames []string, clientIP net.IP) bool {
	for _, name := range clientNames {
		lowerName := strings.ToLower(name)
		if _, found := idx.byID[lowerName]; found {
			return true
		}
		for _, glob := range idx.names {
			if matched, _ := filepath.Match(glob.pattern, lowerName); matched {
				return true
			}
		}
	}
	if clientIP == nil {
		return false
	}
	if _, found := idx.byID[clientIP.String()]; found {
		return true
	}
	for _, cidr := range idx.cidrs {
		if cidr.ipNet.Contains(clientIP) {
			return true
		}
	}

	return false
}

// mostSpecific chooses a literal name, then IP, glob, or longest-prefix CIDR.
// Literal names follow request order; equal-precedence globs and CIDRs follow identifier order.
func (idx *clientIndex[T]) mostSpecific(clientNames []string, clientIP net.IP) (value T, found bool) {
	for _, name := range clientNames {
		if value, found := idx.byID[strings.ToLower(name)]; found {
			return value, true
		}
	}
	if clientIP != nil {
		if value, found := idx.byID[clientIP.String()]; found {
			return value, true
		}
	}
	for _, glob := range idx.names {
		for _, name := range clientNames {
			if matched, _ := filepath.Match(glob.pattern, strings.ToLower(name)); matched {
				return glob.value, true
			}
		}
	}
	bestOnes := -1
	for _, cidr := range idx.cidrs {
		if !cidr.ipNet.Contains(clientIP) {
			continue
		}
		if ones, _ := cidr.ipNet.Mask.Size(); ones > bestOnes {
			value, found, bestOnes = cidr.value, true, ones
		}
	}

	return value, found
}
