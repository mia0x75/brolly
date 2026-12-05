package util

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// RedactURL keeps request credentials out of diagnostic output.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "[redacted URL]"
	}
	if u.User != nil {
		u.User = url.User("REDACTED")
	}
	if u.RawQuery != "" {
		u.RawQuery = "REDACTED"
	}
	u.Fragment = ""
	u.RawFragment = ""

	return u.String()
}

type redactedURLError struct{ err error }

func (e redactedURLError) Error() string {
	if urlErr, ok := errors.AsType[*url.Error](e.err); ok {
		return fmt.Sprintf("%s %q: %s", urlErr.Op, RedactURL(urlErr.URL), redactedURLError{urlErr.Err})
	}
	// net/http can flatten redirect parse errors into text, losing the URL error chain.
	if strings.HasPrefix(e.err.Error(), "failed to parse Location header ") {
		return "invalid redirect Location header"
	}
	if strings.Contains(e.err.Error(), "://") {
		return "error details contain a URL and have been redacted"
	}

	return e.err.Error()
}

func (e redactedURLError) Unwrap() error { return e.err }

// RedactURLError preserves error identity while hiding URLs embedded by net/http.
func RedactURLError(err error) error {
	if _, ok := errors.AsType[*url.Error](err); !ok {
		return err
	}

	return redactedURLError{err}
}

//nolint:gochecknoglobals
var baseTransport *http.Transport

//nolint:gochecknoinits
func init() {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		panic(fmt.Errorf(
			"unsupported Go version: http.DefaultTransport is not of type *http.Transport: it is a %T",
			http.DefaultTransport,
		))
	}

	baseTransport = base
}

// DefaultHTTPTransport returns a new Transport with the same defaults as net/http.
func DefaultHTTPTransport() *http.Transport {
	return baseTransport.Clone()
}

// forwardedHop accepts one unambiguous for= address and rejects unsupported quoting.
func forwardedHop(element string) net.IP {
	var ip net.IP
	for param := range strings.SplitSeq(element, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok || key == "" || value == "" || strings.ContainsAny(key, "\"\\ \t") {
			return nil
		}
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		if strings.ContainsAny(value, "\"\\") {
			return nil
		}
		if !strings.EqualFold(key, "for") {
			continue
		}
		if ip != nil {
			return nil
		}
		if ap, err := netip.ParseAddrPort(value); err == nil {
			value = ap.Addr().String()
		} else if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
			value = value[1 : len(value)-1]
		}
		ip = net.ParseIP(value)
		if ip == nil {
			return nil
		}
	}

	return ip
}

func forwardingChain(values []string, forwarded bool) []net.IP {
	var chain []net.IP
	for _, line := range values {
		for item := range strings.SplitSeq(line, ",") {
			item = strings.TrimSpace(item)
			var ip net.IP
			if forwarded {
				ip = forwardedHop(item)
			} else {
				ip = net.ParseIP(item)
			}
			if ip == nil {
				return nil
			}
			chain = append(chain, ip)
		}
	}

	return chain
}

// HTTPClientIP follows forwarding headers only through explicitly trusted proxy networks.
func HTTPClientIP(r *http.Request, trusted ...*net.IPNet) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil
	}
	// Address bytes omit the zone while To16 preserves the existing IPv4 representation.
	peer := net.IP(addr.AsSlice()).To16()
	isTrusted := func(ip net.IP) bool {
		return slices.ContainsFunc(trusted, func(n *net.IPNet) bool { return n != nil && n.Contains(ip) })
	}
	if !isTrusted(peer) {
		return peer
	}
	var chain []net.IP
	for _, name := range []string{"Forwarded", "X-Forwarded-For"} {
		if values := r.Header.Values(name); len(values) > 0 {
			hops := forwardingChain(values, name == "Forwarded")
			if hops == nil || (chain != nil && !slices.EqualFunc(chain, hops, net.IP.Equal)) {
				return peer
			}
			chain = hops
		}
	}
	ip := peer
	for _, hop := range slices.Backward(chain) {
		ip = hop
		if !isTrusted(ip) {
			break
		}
	}

	return ip
}
