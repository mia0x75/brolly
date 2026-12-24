//go:generate go tool go-enum -f=$GOFILE --marshal --names --values --template ../tools/schemagen/templates/enum_description.tmpl
//go:generate go run ../tools/schemagen
package config

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"

	"github.com/creasty/defaults"
	. "github.com/mia0x75/brolly/config/migration"
	"github.com/mia0x75/brolly/config/schema"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/util"
	"gopkg.in/yaml.v2"
)

const (
	udpPort   = 53
	tlsPort   = 853
	httpsPort = 443
	quicPort  = 853

	secretObfuscator = "********"
)

type Configurable interface {
	// IsEnabled returns true when the receiver is configured.
	IsEnabled() bool

	// LogConfig logs the receiver's configuration.
	//
	// The behavior of this method is undefined when `IsEnabled` returns false.
	LogConfig(logger *slog.Logger)
}

// NetProtocol resolver protocol ENUM(
// tcp+udp // TCP and UDP protocols
// tcp-tls // TCP-TLS protocol
// https // HTTPS protocol
// quic // DNS-over-QUIC protocol
// tcp // TCP protocol
// )
type NetProtocol uint16

// ProxyNone is equivalent to omitting the proxy selection.
const ProxyNone = "none"

func proxyName(selection string) string {
	if selection == ProxyNone {
		return ""
	}

	return selection
}

const (
	proxySchemeSOCKS5 = "socks5"
	proxySchemeHTTP   = "http"
	proxySchemeHTTPS  = "https"
)

func (n NetProtocol) defaultPort() uint16 {
	switch n {
	case NetProtocolTcpUdp, NetProtocolTcp:
		return udpPort
	case NetProtocolTcpTls:
		return tlsPort
	case NetProtocolHttps:
		return httpsPort
	case NetProtocolQuic:
		return quicPort
	}

	return 0
}

// IPVersion represents IP protocol version(s). ENUM(
// dual // Use both IPv4 and IPv6.
// v4 // Use IPv4 only.
// v6 // Use IPv6 only.
// )
type IPVersion uint8

func (ipv IPVersion) Net() string {
	switch ipv {
	case IPVersionDual:
		return "ip"
	case IPVersionV4:
		return "ip4"
	case IPVersionV6:
		return "ip6"
	}

	panic(fmt.Errorf("bad value: %s", ipv))
}

func (ipv IPVersion) QTypes() []dns.Type {
	switch ipv {
	case IPVersionDual:
		return []dns.Type{dns.Type(dns.TypeA), dns.Type(dns.TypeAAAA)}
	case IPVersionV4:
		return []dns.Type{dns.Type(dns.TypeA)}
	case IPVersionV6:
		return []dns.Type{dns.Type(dns.TypeAAAA)}
	}

	panic(fmt.Errorf("bad value: %s", ipv))
}

// TLSVersion represents a TLS protocol version. ENUM(
// 1.0 = 769
// 1.1
// 1.2
// 1.3
// )
type TLSVersion uint16 // values MUST match `tls.VersionTLS*`

func (v *TLSVersion) validate(logger *slog.Logger) {
	// So we get a linting error if it is considered insecure in the future
	minAllowed := tls.Config{MinVersion: tls.VersionTLS12}.MinVersion

	if *v < TLSVersion(minAllowed) {
		def := mustDefault[Config]().MinTLSServeVer

		logger.Warn(fmt.Sprintf("TLS version %s is insecure, using %s instead", v, def))
		*v = def
	}
}

// QueryLogType type of the query log ENUM(
// sqlite // Log each query to a local SQLite database file (default).
// console // Log to console output; the dashboard has no data.
// none // Do not log any queries.
// )
type QueryLogType int16

// InitStrategy startup strategy ENUM(
// blocking // Initialization runs before DNS resolution starts; errors are logged but Brolly keeps running.
// failOnError // Like blocking but Brolly exits with an error if initialization fails.
// fast // Brolly serves DNS immediately and runs initialization in the background.
// )
type InitStrategy uint16

func (s InitStrategy) Do(ctx context.Context, init func(context.Context) error, logErr func(error)) error {
	init = recoverToError(init, func(panicVal any) error {
		return fmt.Errorf("panic during initialization: %v", panicVal)
	})

	if s == InitStrategyFast {
		go func() {
			err := init(ctx)
			if err != nil {
				logErr(err)
			}
		}()

		return nil
	}

	err := init(ctx)
	if err != nil {
		logErr(err)

		if s == InitStrategyFailOnError {
			return fmt.Errorf("initialization failed with strategy %s: %w", s, err)
		}
	}

	return nil
}

// QueryLogField data field to be logged
// ENUM(clientIP,clientName,responseReason,responseAnswer,question,duration)
type QueryLogField string

// ProxyProtocolType is a TCP listener family that requires a PROXY protocol header.
// ENUM(dns,http,https,tls)
type ProxyProtocolType string

// UpstreamStrategy upstream server usage strategy ENUM(
// parallel_best // Picks 2 random weighted resolvers per query and returns the fastest answer (default).
// strict // Queries upstreams in strict order; the next is tried only if the previous fails.
// random // Picks one random weighted resolver per query; another is tried on failure.
// )
type UpstreamStrategy uint8

// ListenConfig is a list of address(es) to listen on
type ListenConfig []string

// UnmarshalText implements `encoding.TextUnmarshaler`.
func (l *ListenConfig) UnmarshalText(data []byte) error {
	addresses := string(data)

	*l = strings.Split(addresses, ",")

	l.prefixPorts()

	return nil
}

// UnmarshalYAML creates a ListenConfig from YAML
func (l *ListenConfig) UnmarshalYAML(unmarshal func(any) error) error {
	// Try parsing as a native YAML array...
	if unmarshal((*[]string)(l)) == nil {
		l.prefixPorts()

		return nil
	}

	// ...if it fails, it should be a comma separated string
	var str string

	if err := unmarshal(&str); err != nil {
		return fmt.Errorf("failed to unmarshal listen config: %w", err)
	}

	return l.UnmarshalText([]byte(str))
}

// prefixPorts ensures all ports have a : prefix
func (l *ListenConfig) prefixPorts() {
	for i, addr := range *l {
		if !strings.ContainsRune(addr, ':') {
			(*l)[i] = ":" + addr
		}
	}
}

func (l ListenConfig) validate() error {
	for _, address := range l {
		normalized := address
		if !strings.ContainsRune(normalized, ':') {
			normalized = ":" + normalized
		}
		_, port, err := net.SplitHostPort(normalized)
		if err != nil {
			return fmt.Errorf("invalid listen address %q: %w", address, err)
		}
		if _, err := ConvertPort(port); err != nil {
			return fmt.Errorf("invalid listen address %q: %w", address, err)
		}
	}

	return nil
}

// UnmarshalYAML creates BootstrapDNS from YAML
func (b *BootstrapDNS) UnmarshalYAML(unmarshal func(any) error) error {
	var single BootstrappedUpstream
	if err := unmarshal(&single); err == nil {
		*b = BootstrapDNS{single}

		return nil
	}

	// bootstrapDNS is used to avoid infinite recursion:
	// if we used BootstrapDNS, unmarshal would just call us again.
	var c bootstrapDNS
	if err := unmarshal(&c); err != nil {
		return fmt.Errorf("failed to unmarshal bootstrap DNS configuration: %w", err)
	}

	*b = BootstrapDNS(c)

	return nil
}

// UnmarshalYAML creates BootstrappedUpstream from YAML
func (b *BootstrappedUpstream) UnmarshalYAML(unmarshal func(any) error) error {
	var address string
	if err := unmarshal(&address); err == nil {
		return b.Upstream.UnmarshalText([]byte(address))
	}

	// bootstrappedUpstream is used to avoid infinite recursion:
	// if we used BootstrappedUpstream, unmarshal would just call us again.
	var c bootstrappedUpstream
	if err := unmarshal(&c); err != nil {
		return fmt.Errorf("failed to unmarshal bootstrapped upstream configuration: %w", err)
	}
	c.Proxy = proxyName(c.Proxy)
	if c.Proxy != "" && c.ResolvFile == "" {
		if c.Upstream.IsDefault() {
			return errors.New("bootstrap proxy requires an upstream or resolvFile")
		}
		c.Upstream.Proxy = c.Proxy
	}

	*b = BootstrappedUpstream(c)

	return nil
}

// Config main configuration
type Config struct {
	// Upstream DNS servers and strategy configuration.
	Upstreams Upstreams `yaml:"upstreams"`
	// IP version used for outgoing connections (dual, v4, v6).
	ConnectIPVersion IPVersion `yaml:"connectIPVersion"`
	// Custom static DNS mappings and zone definitions.
	CustomDNS CustomDNS `yaml:"customDNS"`
	// Conditional upstream resolvers for specific domains.
	Conditional ConditionalUpstream `yaml:"conditional"`
	// Blocking configuration with allow/denylists and client groups.
	Blocking Blocking `yaml:"blocking"`
	// Client name lookup configuration for resolving client identifiers.
	ClientLookup ClientLookup `yaml:"clientLookup"`
	// DNS response caching settings.
	Caching Caching `yaml:"caching"`
	// Query logging configuration.
	QueryLog QueryLog `yaml:"queryLog"`
	// In-memory statistics subsystem (24h window), served at /api/stats.
	Statistics Statistics `yaml:"statistics"`
	// Logging configuration.
	Log log.Config `yaml:"log"`
	// Listen addresses for DNS, HTTPS management, HTTP/HTTPS DoH, and DoT.
	Ports Ports `yaml:"ports"`
	// IPs or CIDRs of HTTP proxies trusted to report the original DNS client address.
	TrustedProxies       []string `yaml:"trustedProxies"`
	parsedTrustedProxies []*net.IPNet
	// Single-user management authentication. Set or reset using brolly auth.
	Auth Auth `yaml:"auth"`
	// Optional management debugging endpoints.
	Debug Debug `yaml:"debug"`
	// Minimum TLS version for DoT, DoH and the HTTPS management server.
	MinTLSServeVer TLSVersion `default:"1.2" yaml:"minTlsServeVersion"`
	// Shared TLS certificate for management, DoH and DoT; if empty, a self-signed certificate is generated.
	CertFile string `yaml:"certFile"`
	// Shared TLS private key for management, DoH and DoT; used with certFile.
	KeyFile string `yaml:"keyFile"`
	// Bootstrap DNS servers used to resolve DoH/DoT upstream hostnames.
	BootstrapDNS BootstrapDNS `yaml:"bootstrapDns"`
	// Named outbound proxy profiles selected independently by upstreams and remote sources.
	Proxies map[string]Secret `yaml:"proxies"`
	// Local hosts file resolution settings.
	HostsFile HostsFile `yaml:"hostsFile"`
	// When enabled, brolly returns NXDOMAIN immediately for non-FQDN queries.
	FQDNOnly FQDNOnly `yaml:"fqdnOnly"`
	// DNS query type filtering configuration.
	Filtering Filtering `yaml:"filtering"`
	// Extended DNS Errors (RFC 8914) configuration.
	EDE EDE `yaml:"ede"`
	// EDNS Client Subnet options.
	ECS ECS `yaml:"ecs"`
	// EDNS options that are passed on between clients and upstreams.
	EDNS EDNS `yaml:"edns"`
	// Special Use Domain Names (SUDN) blocking configuration.
	SUDN SUDN `yaml:"specialUseDomains"`
	// DNS64 synthesis configuration for IPv6-only clients (RFC 6147).
	DNS64 DNS64 `yaml:"dns64"`
	// DNSSEC validation configuration.
	DNSSEC DNSSEC `yaml:"dnssec"`
	// HTTP/3 (DoH3) server configuration.
	HTTP3 HTTP3 `yaml:"http3"`
	// Per-client DNS query rate limiting configuration.
	RateLimit RateLimit `yaml:"rateLimit"`
	// DNS rebinding protection configuration.
	RebindingProtection RebindingProtection `yaml:"rebindingProtection"`

	sourcePath string

	// Deprecated options
	Deprecated struct {
		Upstream            *UpstreamGroups `yaml:"upstream"`
		UpstreamTimeout     *Duration       `yaml:"upstreamTimeout"`
		DisableIPv6         *bool           `yaml:"disableIPv6"`
		LogLevel            *log.Level      `yaml:"logLevel"`
		LogFormat           *log.FormatType `yaml:"logFormat"`
		LogPrivacy          *bool           `yaml:"logPrivacy"`
		LogTimestamp        *bool           `yaml:"logTimestamp"`
		DNSPorts            *ListenConfig   `yaml:"port"`
		HTTPPorts           *ListenConfig   `yaml:"httpPort"`
		HTTPSPorts          *ListenConfig   `yaml:"httpsPort"`
		TLSPorts            *ListenConfig   `yaml:"tlsPort"`
		StartVerifyUpstream *bool           `yaml:"startVerifyUpstream"`
		DoHUserAgent        *string         `yaml:"dohUserAgent"`
	} `yaml:",inline"`
}

type Ports struct {
	// Listen address(es) for DNS over TCP and UDP (default: 53).
	DNS ListenConfig `default:"53" yaml:"dns"`
	// Listen address(es) for HTTPS management (dashboard at /, REST API, optional pprof); shares certFile/keyFile.
	// Without authentication only explicit loopback IP addresses are allowed.
	Admin ListenConfig `yaml:"admin"`
	// Listen address(es) for HTTP DoH only (e.g. behind a TLS reverse proxy).
	HTTP ListenConfig `yaml:"http"`
	// Listen address(es) for HTTPS DoH only, including optional HTTP/3.
	HTTPS ListenConfig `yaml:"https"`
	// Listen address(es) for DNS-over-TLS (DoT).
	TLS ListenConfig `yaml:"tls"`
	// URL path for DoH queries.
	DOHPath string `default:"/dns-query" yaml:"dohPath"`
	// Allow binding the DNS and DoT listeners to addresses that are not yet assigned to a network
	// interface, via the Linux IP_FREEBIND socket option (e.g. for Tailscale/WireGuard/VRRP addresses
	// brought up after startup). Has no effect on wildcard binds and is ignored, with a warning, on
	// non-Linux platforms.
	FreeBind bool `default:"false" yaml:"freeBind"`
	// PROXY protocol listener families. List the TCP listeners that sit behind a trusted proxy and
	// must require a PROXY protocol header before the connection is handled, e.g. [https, tls].
	ProxyProtocol ProxyProtocolListeners `yaml:"proxyProtocol"`
}

// ProxyProtocolListeners is the set of TCP listener families that require a PROXY protocol header.
type ProxyProtocolListeners []ProxyProtocolType

// Has reports whether the given listener family requires the PROXY protocol.
func (p ProxyProtocolListeners) Has(t ProxyProtocolType) bool {
	return slices.Contains(p, t)
}

func (c *Ports) LogConfig(logger *slog.Logger) {
	logger.Info(fmt.Sprintf("DNS      = %s", c.DNS))
	logger.Info(fmt.Sprintf("TLS      = %s", c.TLS))
	logger.Info(fmt.Sprintf("ADMIN    = %s", c.Admin))
	logger.Info(fmt.Sprintf("HTTP     = %s", c.HTTP))
	logger.Info(fmt.Sprintf("HTTPS    = %s", c.HTTPS))
	if len(c.Admin) == 0 && (len(c.HTTP) != 0 || len(c.HTTPS) != 0) {
		logger.Warn("ports.http/ports.https serve DoH only; set ports.admin for the dashboard and API")
	}
	logger.Info("DOHPath  = " + c.DOHPath)
	logger.Info(fmt.Sprintf("FreeBind = %t", c.FreeBind))
	logger.Info(fmt.Sprintf("PROXY protocol = %s", c.ProxyProtocol))
}

func (c *Ports) validate() error {
	for _, listener := range []struct {
		name      string
		addresses ListenConfig
	}{
		{string(ProxyProtocolTypeDns), c.DNS},
		{"admin", c.Admin},
		{string(ProxyProtocolTypeHttp), c.HTTP},
		{string(ProxyProtocolTypeHttps), c.HTTPS},
		{string(ProxyProtocolTypeTls), c.TLS},
	} {
		if err := listener.addresses.validate(); err != nil {
			return fmt.Errorf("invalid ports.%s: %w", listener.name, err)
		}
	}
	if c.DOHPath == "" {
		return errors.New("dohPath must not be empty")
	}

	if !strings.HasPrefix(c.DOHPath, "/") {
		return fmt.Errorf("dohPath must start with '/', got %q", c.DOHPath)
	}

	if strings.ContainsAny(c.DOHPath, " \t") {
		return fmt.Errorf("dohPath must not contain whitespace, got %q", c.DOHPath)
	}

	if strings.Contains(c.DOHPath, "?") {
		return fmt.Errorf("dohPath must not contain '?', got %q", c.DOHPath)
	}

	if strings.Contains(c.DOHPath, "#") {
		return fmt.Errorf("dohPath must not contain '#', got %q", c.DOHPath)
	}

	if strings.ContainsAny(c.DOHPath, "{}*") {
		return fmt.Errorf("dohPath must be a static path without route patterns, got %q", c.DOHPath)
	}

	seenProxyProtocolListeners := make(map[ProxyProtocolType]struct{}, len(c.ProxyProtocol))
	for _, listener := range c.ProxyProtocol {
		if _, ok := seenProxyProtocolListeners[listener]; ok {
			return fmt.Errorf("ports.proxyProtocol contains duplicate listener family %q", listener)
		}

		seenProxyProtocolListeners[listener] = struct{}{}
	}

	for _, listener := range c.ProxyProtocol {
		if listenConfig, ok := c.proxyProtocolListenConfig(listener); ok && len(listenConfig) == 0 {
			return fmt.Errorf("ports.proxyProtocol includes %q but ports.%s is empty", listener, listener)
		}
	}

	return nil
}

func (c *Ports) proxyProtocolListenConfig(listener ProxyProtocolType) (ListenConfig, bool) {
	switch listener {
	case ProxyProtocolTypeDns:
		return c.DNS, true
	case ProxyProtocolTypeHttp:
		return c.HTTP, true
	case ProxyProtocolTypeHttps:
		return c.HTTPS, true
	case ProxyProtocolTypeTls:
		return c.TLS, true
	default:
		return nil, false
	}
}

// PrivilegedPortCeiling is the first non-privileged TCP/UDP port. Ports below
// it require CAP_NET_BIND_SERVICE (or root) to bind on Linux.
const PrivilegedPortCeiling = 1024

// PrivilegedPorts returns the configured listen addresses across DNS, admin, HTTP,
// HTTPS and TLS whose port is below PrivilegedPortCeiling.
func (p *Ports) PrivilegedPorts() []string {
	return p.PortsBelow(PrivilegedPortCeiling)
}

// PortsBelow returns configured listen addresses whose port is below limit.
func (p *Ports) PortsBelow(limit uint16) []string {
	var below []string

	for _, lc := range []ListenConfig{p.DNS, p.Admin, p.HTTP, p.HTTPS, p.TLS} {
		for _, addr := range lc {
			// Port 0 (OS-assigned ephemeral port) is never privileged.
			if port, ok := extractPort(addr); ok && port > 0 && port < limit {
				below = append(below, addr)
			}
		}
	}

	return below
}

// extractPort returns the port number of a listen address. It accepts every
// ListenConfig form: "53", ":53", "1.2.3.4:53", "[::1]:853", "host:5353".
func extractPort(addr string) (uint16, bool) {
	if addr == "" {
		return 0, false
	}

	portStr := addr
	if _, splitPort, err := net.SplitHostPort(addr); err == nil {
		portStr = splitPort
	}

	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return 0, false
	}

	return uint16(port), true
}

// split in two types to avoid infinite recursion. See `BootstrapDNS.UnmarshalYAML`.
type (
	BootstrapDNS bootstrapDNS
	bootstrapDNS []BootstrappedUpstream
)

func (b *BootstrapDNS) IsEnabled() bool {
	return len(*b) != 0
}

func (b *BootstrapDNS) LogConfig(*slog.Logger) {
	// This should not be called, at least for now:
	// The Boostrap resolver is not in the chain and thus its config is not logged
	panic("not implemented")
}

// split in two types to avoid infinite recursion. See `BootstrappedUpstream.UnmarshalYAML`.
type (
	BootstrappedUpstream bootstrappedUpstream
	bootstrappedUpstream struct {
		Upstream Upstream `yaml:"upstream"`
		Proxy    string   `yaml:"proxy"`
		IPs      []net.IP `yaml:"ips"`
		// Optional: read bootstrap nameservers from a resolv.conf(5) file at this path instead of listing them inline.
		ResolvFile string `yaml:"resolvFile"`
	}
)

type (
	FQDNOnly = toEnable
	EDE      = toEnable
)

type toEnable struct {
	Enable bool `default:"false" yaml:"enable"`
}

// IsEnabled implements `config.Configurable`.
func (c *toEnable) IsEnabled() bool {
	return c.Enable
}

// LogConfig implements `config.Configurable`.
func (c *toEnable) LogConfig(logger *slog.Logger) {
	logger.Info("enabled")
}

type Init struct {
	// Startup strategy controlling how initialization failures are handled.
	Strategy InitStrategy `default:"blocking" yaml:"strategy"`
}

func (c *Init) LogConfig(logger *slog.Logger) {
	if logger.Enabled(context.TODO(), slog.LevelDebug) {
		logger.Debug(fmt.Sprintf("strategy = %s", c.Strategy))
	}
}

type SourceLoading struct {
	Init `yaml:",inline"`

	// Maximum number of sources downloaded and processed concurrently (default: 4).
	Concurrency uint `default:"4" yaml:"concurrency"`
	// Maximum number of blocking list groups loaded concurrently; 0 selects a value
	// from the number of groups and `concurrency` (default: auto). Ignored by hostsFile.
	GroupConcurrency uint `default:"0" yaml:"groupConcurrency"`
	// Maximum parse errors per source before the source is considered invalid; -1 disables the limit.
	MaxErrorsPerSource int `default:"5" yaml:"maxErrorsPerSource"`
	// How often sources are reloaded; a value of 0 or less disables periodic refresh (default: 4h).
	RefreshPeriod Duration `default:"4h" yaml:"refreshPeriod"`
	// HTTP(S) download settings for remote sources.
	Downloads Downloader `yaml:"downloads"`
	// ProxyProfiles is populated from the root proxies map after YAML decoding.
	ProxyProfiles map[string]Secret `yaml:"-"`
}

func (c *SourceLoading) LogConfig(logger *slog.Logger) {
	c.Init.LogConfig(logger)
	logger.Info(fmt.Sprintf("concurrency = %d", c.Concurrency))

	if c.GroupConcurrency > 0 {
		logger.Info(fmt.Sprintf("groupConcurrency = %d", c.GroupConcurrency))
	} else {
		logger.Info("groupConcurrency = auto")
	}

	if logger.Enabled(context.TODO(), slog.LevelDebug) {
		logger.Debug(fmt.Sprintf("maxErrorsPerSource = %d", c.MaxErrorsPerSource))
	}

	if c.RefreshPeriod.IsAboveZero() {
		logger.Info(fmt.Sprintf("refresh = every %s", c.RefreshPeriod))
	} else {
		logger.Debug("refresh = disabled")
	}

	logger.Info("downloads:")
	log.WithIndent(logger, "  ", c.Downloads.LogConfig)
}

func (c *SourceLoading) StartPeriodicRefresh(
	ctx context.Context, refresh func(context.Context) error, logErr func(error),
) error {
	err := c.Strategy.Do(ctx, refresh, logErr)
	if err != nil {
		return fmt.Errorf("failed to start periodic refresh: %w", err)
	}

	if c.RefreshPeriod > 0 {
		go c.periodically(ctx, refresh, logErr)
	}

	return nil
}

func (c *SourceLoading) periodically(
	ctx context.Context, refresh func(context.Context) error, logErr func(error),
) {
	refresh = recoverToError(refresh, func(panicVal any) error {
		return fmt.Errorf("panic during refresh: %v", panicVal)
	})

	ticker := time.NewTicker(c.RefreshPeriod.ToDuration())
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			err := refresh(ctx)
			if err != nil {
				logErr(err)
			}

		case <-ctx.Done():
			return
		}
	}
}

func recoverToError(do func(context.Context) error, onPanic func(any) error) func(context.Context) error {
	return func(ctx context.Context) (rerr error) {
		defer func() {
			if val := recover(); val != nil {
				rerr = onPanic(val)
			}
		}()

		return do(ctx)
	}
}

type Downloader struct {
	// Timeout per download attempt (default: 5s).
	Timeout Duration `default:"5s" yaml:"timeout"`
	// Timeout for reading the download response body (default: 20s).
	ReadTimeout Duration `default:"20s" yaml:"readTimeout"`
	// Timeout from starting a download attempt until response headers arrive (default: 20s).
	ReadHeaderTimeout Duration `default:"20s" yaml:"readHeaderTimeout"`
	// Deprecated: ignored; local cache writes do not support deadlines.
	WriteTimeout Duration `default:"20s" yaml:"writeTimeout"`
	// Number of download attempts before giving up (default: 3).
	Attempts uint `default:"3" yaml:"attempts"`
	// Pause between consecutive download attempts (default: 500ms).
	Cooldown Duration `default:"500ms" yaml:"cooldown"`
	// Directory for the on-disk download cache. When empty (default), downloads are
	// fully stateless: nothing is written to disk and every source is downloaded in
	// full on every refresh. When set, brolly uses HTTP conditional requests and
	// serves unchanged/unavailable sources from this directory. Must be writable by
	// the user brolly runs as (UID 100 in the container image), otherwise caching is
	// silently skipped and downloads stay stateless.
	CachePath string `yaml:"cachePath"`
}

func (c *Downloader) LogConfig(logger *slog.Logger) {
	logger.Info(fmt.Sprintf("timeout = %s", c.Timeout))
	logger.Info(fmt.Sprintf("attempts = %d", c.Attempts))
	if logger.Enabled(context.TODO(), slog.LevelDebug) {
		logger.Debug(fmt.Sprintf("cooldown = %s", c.Cooldown))
	}

	if c.CachePath != "" {
		logger.Info("cachePath = " + c.CachePath)
	} else {
		logger.Debug("cachePath = (disabled, stateless downloads)")
	}
}

func WithDefaults[T any]() (T, error) {
	var cfg T

	if err := defaults.Set(&cfg); err != nil {
		return cfg, fmt.Errorf("can't apply %T defaults: %w", cfg, err)
	}

	return cfg, nil
}

func mustDefault[T any]() T {
	cfg, err := WithDefaults[T]()
	if err != nil {
		util.FatalOnError("broken defaults", err)
	}

	return cfg
}

// LoadConfig creates new config from YAML file or a directory containing YAML files
func LoadConfig(path string, mandatory bool) (rCfg *Config, rerr error) {
	logger := log.Log()

	return loadConfig(logger, path, mandatory)
}

// LoadConfigWithLogger is LoadConfig logging what it finds in the config to logger
func LoadConfigWithLogger(logger *slog.Logger, path string, mandatory bool) (*Config, error) {
	return loadConfig(logger, path, mandatory)
}

// loading is the logger of the config load in progress, for the checks that run while
// yaml decodes a value and so can't be handed one
//
//nolint:gochecknoglobals
var loading atomic.Pointer[slog.Logger]

// loadMu serializes loads, so loading belongs to one load at a time
//
//nolint:gochecknoglobals
var loadMu sync.Mutex

// loadLogger returns the logger of the config load in progress, or the global logger
func loadLogger() *slog.Logger {
	if logger := loading.Load(); logger != nil {
		return logger
	}

	return log.Log()
}

func loadConfig(logger *slog.Logger, path string, mandatory bool) (rCfg *Config, rerr error) {
	cfg, err := WithDefaults[Config]()
	if err != nil {
		return nil, fmt.Errorf("failed to apply default configuration: %w", err)
	}
	cfg.sourcePath, err = filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("can't resolve configuration path: %w", err)
	}

	defer func() {
		if rerr == nil {
			util.LogPrivacy.Store(rCfg.Log.Privacy)
		}
	}()

	loadMu.Lock()
	defer loadMu.Unlock()

	loading.Store(logger)
	defer loading.Store(nil)

	fs, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !mandatory {
			// config file does not exist
			// return config with default values
			return &cfg, nil
		}

		return nil, fmt.Errorf("can't read config file(s): %w", err)
	}

	data, sources, prettyPath, err := readConfigSource(logger, path, fs)
	if err != nil {
		return nil, err
	}

	cfg.CustomDNS.Zone.configPath = prettyPath

	err = unmarshalConfig(logger, data, &cfg, sources)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal config from %s: %w", prettyPath, err)
	}

	if err := cfg.validate(logger); err != nil {
		return nil, err
	}

	if err := cfg.Ports.validate(); err != nil {
		return nil, err
	}

	// Normalize rewrite keys to lowercase after unmarshaling
	cfg.CustomDNS.NormalizeRewrites()
	cfg.Conditional.NormalizeRewrites()

	return &cfg, nil
}

// readConfigSource reads the raw config bytes for path, which is either a
// single YAML file or a directory of YAML files merged in walk order. For a
// directory it logs the merge order (so failures still name the files), then
// merges and returns the per-file sources for post-merge error attribution.
// prettyPath is the user-facing path used in error messages.
func readConfigSource(
	logger *slog.Logger, path string, fs os.FileInfo,
) (data []byte, sources []configFile, prettyPath string, err error) {
	if fs.IsDir() {
		prettyPath = filepath.Join(path, "*")

		sources, err = readFromDir(path)
		if err != nil {
			return nil, nil, "", fmt.Errorf("can't read config files: %w", err)
		}

		logConfigSources(logger, sources)

		data, err = mergeConfigFiles(sources)
		if err != nil {
			return nil, nil, "", fmt.Errorf("can't merge config files: %w", err)
		}

		return data, sources, prettyPath, nil
	}

	prettyPath = path

	data, err = os.ReadFile(path)
	if err != nil {
		return nil, nil, "", fmt.Errorf("can't read config file: %w", err)
	}

	return data, sources, prettyPath, nil
}

// isYAMLFile checks if a file path has a YAML extension (.yml or .yaml)
func isYAMLFile(filePath string) bool {
	return strings.HasSuffix(filePath, ".yml") || strings.HasSuffix(filePath, ".yaml")
}

// readFromDir collects all YAML config files under path in lexical walk
// order, which defines the merge precedence (later files win).
func readFromDir(path string) ([]configFile, error) {
	var files []configFile

	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve config directory %s: %w", path, err)
	}

	err = filepath.WalkDir(root, func(filePath string, d os.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("error accessing %s: %w", filePath, err)
		}

		if root == filePath {
			return nil
		}

		// Ignore non YAML files
		if !isYAMLFile(filePath) {
			return nil
		}

		isRegular, err := isRegularFile(filePath)
		if err != nil {
			return fmt.Errorf("failed to stat file %s: %w", filePath, err)
		}

		// Ignore non regular files (directories, sockets, etc.)
		if !isRegular {
			return nil
		}

		fileData, err := os.ReadFile(filePath) //nolint:gosec // config dir is admin-controlled; TOCTOU risk is acceptable
		if err != nil {
			return fmt.Errorf("failed to read config file %s: %w", filePath, err)
		}

		files = append(files, configFile{path: filePath, data: fileData})

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to walk directory %s: %w", path, err)
	}

	return files, nil
}

// logConfigSources logs the merge order so users can tell which file wins a
// conflict.
func logConfigSources(logger *slog.Logger, files []configFile) {
	if len(files) == 0 {
		return
	}

	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.path)
	}

	logger.Info("loading config files in merge order (later files win conflicts): " + strings.Join(paths, ", "))
}

// isRegularFile follows symlinks, so the result is `true` for a symlink to a regular file.
func isRegularFile(path string) (bool, error) {
	stat, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("failed to stat %s: %w", path, err)
	}

	isRegular := stat.Mode()&os.ModeType == 0

	return isRegular, nil
}

// unmarshalConfig decodes data into cfg. sources, when non-empty, are the
// individual files that were merged to produce data; they are used to attribute
// schema findings to specific source files on the error path.
func unmarshalConfig(logger *slog.Logger, data []byte, cfg *Config, sources []configFile) error {
	err := decodeConfigYAML(data, cfg)
	if err != nil {
		// Enrich the already-failing path with field-path schema errors,
		// keeping the underlying yaml error for detail. This never rejects a
		// config brolly would accept: we only reach here because
		// UnmarshalStrict already failed.
		// In folder mode the yaml error's line numbers refer to the merged
		// document, not any source file; the reconciled findings below carry
		// the file attribution.
		if lines := reconcileSchemaErrors(data, sources); len(lines) > 0 {
			return fmt.Errorf("wrong file structure: %w\n%s", err, strings.Join(lines, "\n"))
		}

		return fmt.Errorf("wrong file structure: %w", err)
	}
	// Success path: the schema disagreeing here is a potential gap in the
	// schema, never a config error. Warn, never fail.
	if schemaErrs, sErr := schema.ValidateYAML(data); sErr == nil && len(schemaErrs) > 0 {
		for _, e := range schemaErrs {
			logger.Warn(fmt.Sprintf("config does not match schema (possible schema gap, please report): %s", e))
		}
	}

	usesDepredOpts := cfg.migrate(logger)
	if usesDepredOpts {
		logger.Error("configuration uses deprecated options, see warning logs for details")
	}

	return nil
}

func decodeConfigYAML(data []byte, target any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.SetStrict(true)
	if err := decoder.Decode(target); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("configuration must contain a single YAML document")
	}

	return nil
}

// reconcileSchemaErrors validates the merged document and returns an indented
// bullet list of findings attributed to their source files where possible.
//
// Algorithm:
//   - mergedFindings = schema.ValidateYAML(data)  — ground truth post-merge.
//   - perSource[i]   = set of finding strings from validating sources[i],
//     merged with itself first so multi-document files are checked in full.
//   - For each merged finding: emit one line per matching source file, or a
//     plain line when no source file reproduces the finding.
//
// Each merged finding appears exactly once. False per-file findings (not
// present in the merged set) are never shown. With sources nil/empty every
// finding is plain — byte-identical to the former single-file output.
func reconcileSchemaErrors(data []byte, sources []configFile) []string {
	mergedErrs, sErr := schema.ValidateYAML(data)
	if sErr != nil || len(mergedErrs) == 0 {
		return nil
	}

	// Build a per-source set of finding strings for attribution.
	perSource := make([]map[string]struct{}, len(sources))

	for i, src := range sources {
		set := make(map[string]struct{})

		// Validate the source the same multi-document-aware way it was merged.
		// schema.ValidateYAML uses yaml.v2's single-document Unmarshal, so a
		// multi-document file (---) would otherwise only have its first
		// document checked, dropping attribution for findings introduced by a
		// later document. Merging the file with itself collapses its documents
		// exactly as the real merge did, so attribution sees every document.
		if srcData, mErr := mergeConfigFiles([]configFile{src}); mErr == nil {
			if srcErrs, sErr2 := schema.ValidateYAML(srcData); sErr2 == nil {
				for _, e := range srcErrs {
					set[e.String()] = struct{}{}
				}
			}
		}

		perSource[i] = set
	}

	// Emit each merged finding once, attributed to matching source files or plain.
	lines := make([]string, 0, len(mergedErrs))

	for _, f := range mergedErrs {
		key := f.String()
		attributed := false

		for i, src := range sources {
			if _, ok := perSource[i][key]; ok {
				lines = append(lines, "  - "+src.path+": "+key)
				attributed = true
			}
		}

		if !attributed {
			lines = append(lines, "  - "+key)
		}
	}

	return lines
}

func (cfg *Config) migrate(logger *slog.Logger) bool {
	usesDepredOpts := Migrate(logger, "", cfg.Deprecated, map[string]Migrator{
		"upstream":        Move(To("upstreams.groups", &cfg.Upstreams)),
		"upstreamTimeout": Move(To("upstreams.timeout", &cfg.Upstreams)),
		"disableIPv6": Apply(To("filtering.queryTypes", &cfg.Filtering), func(oldValue bool) {
			if oldValue {
				cfg.Filtering.QueryTypes.Insert(dns.Type(dns.TypeAAAA))
			}
		}),
		"port":         Move(To("ports.dns", &cfg.Ports)),
		"httpPort":     Move(To("ports.http", &cfg.Ports)),
		"httpsPort":    Move(To("ports.https", &cfg.Ports)),
		"tlsPort":      Move(To("ports.tls", &cfg.Ports)),
		"logLevel":     Move(To("log.level", &cfg.Log)),
		"logFormat":    Move(To("log.format", &cfg.Log)),
		"logPrivacy":   Move(To("log.privacy", &cfg.Log)),
		"logTimestamp": Move(To("log.timestamp", &cfg.Log)),
		"dohUserAgent": Move(To("upstreams.userAgent", &cfg.Upstreams)),
		"startVerifyUpstream": Apply(To("upstreams.init.strategy", &cfg.Upstreams.Init), func(value bool) {
			if value {
				cfg.Upstreams.Init.Strategy = InitStrategyFailOnError
			} else {
				cfg.Upstreams.Init.Strategy = InitStrategyFast
			}
		}),
	})

	usesDepredOpts = cfg.Blocking.migrate(logger) || usesDepredOpts
	usesDepredOpts = cfg.HostsFile.migrate(logger) || usesDepredOpts

	return usesDepredOpts
}

// ParsedTrustedProxies returns the proxy networks validated at configuration load.
func (cfg *Config) ParsedTrustedProxies() []*net.IPNet {
	if cfg == nil {
		return nil
	}

	return cfg.parsedTrustedProxies
}

func (cfg *Config) validate(logger *slog.Logger) error {
	if err := cfg.validateProxyConfiguration(); err != nil {
		return err
	}
	cfg.parsedTrustedProxies = nil
	parsed := make([]*net.IPNet, 0, len(cfg.TrustedProxies))
	for _, entry := range cfg.TrustedProxies {
		network, err := parseCIDRorIP(entry)
		if err != nil {
			return fmt.Errorf("trustedProxies: %w", err)
		}
		parsed = append(parsed, network)
	}
	cfg.parsedTrustedProxies = parsed
	if err := cfg.Auth.validate(); err != nil {
		return fmt.Errorf("invalid auth configuration: %w", err)
	}
	cfg.MinTLSServeVer.validate(logger)
	cfg.Upstreams.validate(logger)

	// Blocking validation
	if err := cfg.Blocking.validate(); err != nil {
		return fmt.Errorf("invalid blocking configuration: %w", err)
	}

	if err := cfg.CustomDNS.validate(); err != nil {
		return err
	}
	if err := cfg.HostsFile.validate(); err != nil {
		return err
	}

	// DNS64 validation
	if err := cfg.DNS64.validate(logger, &cfg.Filtering, &cfg.Caching); err != nil {
		return err
	}
	if err := cfg.Caching.validate(); err != nil {
		return err
	}

	if err := cfg.RateLimit.validate(); err != nil {
		return err
	}
	if err := cfg.Statistics.validate(); err != nil {
		return err
	}
	if err := cfg.QueryLog.validate(); err != nil {
		return err
	}

	if err := cfg.EDNS.validate(); err != nil {
		return err
	}

	return cfg.RebindingProtection.validate()
}

func (cfg *Config) validateProxyConfiguration() error {
	if err := validateProxyProfiles(cfg.Proxies); err != nil {
		return err
	}
	cfg.Upstreams.ProxyProfiles = cfg.Proxies
	cfg.Blocking.Loading.ProxyProfiles = cfg.Proxies
	cfg.HostsFile.Loading.ProxyProfiles = cfg.Proxies
	for _, upstreams := range cfg.Upstreams.Groups {
		for _, upstream := range upstreams {
			if err := validateProxySelection(cfg.Proxies, upstream.Proxy, upstream.Net); err != nil {
				return fmt.Errorf("upstreams: %w", err)
			}
		}
	}
	for _, entry := range cfg.BootstrapDNS {
		upstream := entry.Upstream
		if entry.ResolvFile != "" {
			upstream.Proxy = entry.Proxy
		}
		if err := validateProxySelection(cfg.Proxies, upstream.Proxy, upstream.Net); err != nil {
			return fmt.Errorf("bootstrapDns: %w", err)
		}
	}
	for _, upstreams := range cfg.Conditional.Mapping.Upstreams {
		for _, upstream := range upstreams {
			if err := validateProxySelection(cfg.Proxies, upstream.Proxy, upstream.Net); err != nil {
				return fmt.Errorf("conditional: %w", err)
			}
		}
	}
	if !cfg.ClientLookup.Upstream.IsDefault() {
		upstream := cfg.ClientLookup.Upstream
		if err := validateProxySelection(cfg.Proxies, upstream.Proxy, upstream.Net); err != nil {
			return fmt.Errorf("clientLookup: %w", err)
		}
	}
	if err := cfg.Blocking.validateProxySelections(cfg.Proxies); err != nil {
		return err
	}

	return validateListProxySelections(cfg.Proxies, "hostsFile", cfg.HostsFile.Sources)
}

func validateProxyProfiles(profiles map[string]Secret) error {
	for name, address := range profiles {
		if name == "" || name == ProxyNone || strings.TrimSpace(name) != name {
			return fmt.Errorf("invalid proxy profile name %q", name)
		}
		parsed, err := url.Parse(address.Reveal())
		if err != nil || parsed.Hostname() == "" {
			return fmt.Errorf("proxy profile %q must be a URL with a host", name)
		}
		if parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("proxy profile %q cannot contain a path, query or fragment", name)
		}
		if parsed.Port() != "" || strings.HasSuffix(parsed.Host, ":") {
			if port, err := ConvertPort(parsed.Port()); err != nil || port == 0 {
				return fmt.Errorf("proxy profile %q has an invalid port", name)
			}
		}
		switch parsed.Scheme {
		case proxySchemeSOCKS5, proxySchemeHTTP, proxySchemeHTTPS:
		default:
			return fmt.Errorf("proxy profile %q has unsupported proxy scheme %q", name, parsed.Scheme)
		}
	}

	return nil
}

func validateProxySelection(profiles map[string]Secret, selection string, protocol NetProtocol) error {
	if selection == "" || selection == ProxyNone {
		return nil
	}
	address, ok := profiles[selection]
	if !ok {
		return fmt.Errorf("unknown proxy profile %q", selection)
	}
	parsed, err := url.Parse(address.Reveal())
	if err != nil {
		return fmt.Errorf("invalid proxy profile %q", selection)
	}
	if parsed.Scheme == proxySchemeSOCKS5 {
		return nil
	}
	switch protocol {
	case NetProtocolTcpUdp:
		return errors.New("HTTP proxies cannot proxy UDP DNS; use tcp:// or SOCKS5")
	case NetProtocolQuic:
		return errors.New("HTTP proxies cannot proxy DoQ")
	case NetProtocolTcp, NetProtocolTcpTls, NetProtocolHttps:
		return nil
	}

	return nil
}

// ConvertPort converts string representation into a valid port (0 - 65535)
func ConvertPort(in string) (uint16, error) {
	const (
		base    = 10
		bitSize = 16
	)

	p, err := strconv.ParseUint(strings.TrimSpace(in), base, bitSize)
	if err != nil {
		return 0, fmt.Errorf("invalid port number '%s': %w", in, err)
	}

	return uint16(p), nil
}
