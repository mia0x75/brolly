package util

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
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

// HTTPClientIP uses the connection address (including configured PROXY protocol), never spoofable HTTP headers.
func HTTPClientIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil
	}
	// Address bytes omit the zone while To16 preserves the existing IPv4 representation.
	return net.IP(addr.AsSlice()).To16()
}
