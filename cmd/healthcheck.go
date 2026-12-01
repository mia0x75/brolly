package cmd

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/miekg/dns"
	"github.com/spf13/cobra"
)

const (
	defaultDNSPort            = 53
	defaultIPAddress          = "127.0.0.1"
	healthcheckTimeout        = 2 * time.Second
	healthcheckDNSContentType = "application/dns-message"
)

type healthcheckEndpoint struct {
	url.URL

	proxyProtocol bool
}

func NewHealthcheckCommand() *cobra.Command {
	client := &dns.Client{Net: "tcp"}
	var endpoint healthcheckEndpoint
	c := &cobra.Command{
		Use:   "healthcheck",
		Short: "performs healthcheck",
		// Load the configuration like every other subcommand, so the defaults below can
		// follow `ports.dns`. A missing or unusable config must not break the
		// healthcheck: it then keeps working with the flag defaults, exactly as before,
		// and logs why it can't use the config.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			_ = args

			var cfg *config.Config
			err := resolveConfigPath(cmd)
			if err == nil {
				cfg, err = initConfig()
			}
			client = &dns.Client{Net: "tcp"}
			endpoint = healthcheckEndpoint{}
			if err != nil {
				log.Log().Warn(fmt.Sprintf("using the flag defaults: %v", err))

				return nil
			}
			endpoint, err = configureHealthcheck(cmd, cfg, client)

			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return healthcheck(cmd, args, client, endpoint)
		},
	}

	c.Flags().Uint16P("port", "p", defaultDNSPort, "brolly port")
	c.Flags().StringP("bindip", "b", defaultIPAddress, "brolly host binding ip address")

	return c
}

func configureHealthcheck(cmd *cobra.Command, cfg *config.Config, client *dns.Client) (healthcheckEndpoint, error) {
	if len(cfg.Ports.DNS) != 0 {
		if cfg.Ports.ProxyProtocol.Has(config.ProxyProtocolTypeDns) {
			client.Net = "udp"
		}

		return healthcheckEndpoint{}, nil
	}
	var endpoint healthcheckEndpoint
	var address string
	switch {
	case len(cfg.Ports.TLS) != 0:
		address = cfg.Ports.TLS[0]
		client.Net = "tcp-tls"
		endpoint.proxyProtocol = cfg.Ports.ProxyProtocol.Has(config.ProxyProtocolTypeTls)
	case len(cfg.Ports.HTTPS) != 0:
		address = cfg.Ports.HTTPS[0]
		endpoint.URL = url.URL{Scheme: "https", Path: cfg.Ports.DOHPath}
		endpoint.proxyProtocol = cfg.Ports.ProxyProtocol.Has(config.ProxyProtocolTypeHttps)
	case len(cfg.Ports.HTTP) != 0:
		address = cfg.Ports.HTTP[0]
		endpoint.URL = url.URL{Scheme: "http", Path: cfg.Ports.DOHPath}
		endpoint.proxyProtocol = cfg.Ports.ProxyProtocol.Has(config.ProxyProtocolTypeHttp)
	default:
		return healthcheckEndpoint{}, nil
	}
	host, port, err := splitListenAddress(address)
	if err != nil {
		return healthcheckEndpoint{}, fmt.Errorf("can't parse healthcheck listener: %w", err)
	}
	dnsHost, dnsPort = defaultIPAddress, port
	if host != "" && !net.ParseIP(host).IsUnspecified() {
		dnsHost = host
	}
	if client.Net == "tcp-tls" || endpoint.Scheme == "https" {
		tlsHost := dnsHost
		if cmd.Flags().Changed("bindip") {
			tlsHost, _ = cmd.Flags().GetString("bindip")
		}
		client.TLSConfig, err = healthcheckTLSConfig(cfg.CertFile, tlsHost)
		if err != nil {
			return healthcheckEndpoint{}, err
		}
	}

	return endpoint, nil
}

func healthcheckTLSConfig(certFile, host string) (*tls.Config, error) {
	configuration := &tls.Config{MinVersion: tls.VersionTLS12}
	if certFile == "" {
		// Ephemeral certificates have no trust anchor; only credential-free loopback liveness skips identity checks.
		configuration.InsecureSkipVerify = net.ParseIP(host).IsLoopback()

		return configuration, nil
	}
	data, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("can't read healthcheck TLS certificate: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("healthcheck TLS certificate contains no certificates")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("can't parse healthcheck TLS certificate: %w", err)
	}
	configuration.RootCAs = x509.NewCertPool()
	configuration.RootCAs.AddCert(certificate)
	if net.ParseIP(host).IsLoopback() {
		// A local bind address need not appear in the configured certificate's identities.
		if len(certificate.DNSNames) != 0 {
			configuration.ServerName = strings.Replace(certificate.DNSNames[0], "*", "healthcheck", 1)
		} else if len(certificate.IPAddresses) != 0 {
			configuration.ServerName = certificate.IPAddresses[0].String()
		}
	}

	return configuration, nil
}

func exchangeHealthcheckDoH(
	ctx context.Context, endpoint healthcheckEndpoint, query *dns.Msg, tlsConfig *tls.Config,
) (*dns.Msg, error) {
	wire, err := query.Pack()
	if err != nil {
		return nil, fmt.Errorf("can't encode healthcheck DNS query: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", healthcheckDNSContentType)
	request.Header.Set("Accept", healthcheckDNSContentType)
	transport := &http.Transport{TLSClientConfig: tlsConfig}
	if endpoint.proxyProtocol {
		transport.DialContext = dialHealthcheckProxy
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   healthcheckTimeout,
		// A redirect must not carry the local TLS policy to a different endpoint.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("healthcheck DoH HTTP status: %s", response.Status)
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != healthcheckDNSContentType {
		return nil, errors.New("healthcheck DoH response is not a DNS message")
	}
	wire, err = io.ReadAll(io.LimitReader(response.Body, dns.MaxMsgSize+1))
	if err != nil {
		return nil, fmt.Errorf("can't read healthcheck DNS response: %w", err)
	}
	if len(wire) > dns.MaxMsgSize {
		return nil, errors.New("healthcheck DNS response is too large")
	}
	reply := new(dns.Msg)
	if err := reply.Unpack(wire); err != nil {
		return nil, fmt.Errorf("can't decode healthcheck DNS response: %w", err)
	}

	return reply, nil
}

func dialHealthcheckProxy(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: healthcheckTimeout}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if err = conn.SetDeadline(time.Now().Add(healthcheckTimeout)); err == nil {
		// The prefix must reach the listener before any HTTP or TLS bytes.
		_, err = io.WriteString(conn, "PROXY UNKNOWN\r\n")
	}
	if err != nil {
		_ = conn.Close()

		return nil, fmt.Errorf("can't send healthcheck PROXY header: %w", err)
	}

	return conn, nil
}

func exchangeHealthcheckProxyDNS(
	ctx context.Context, client *dns.Client, query *dns.Msg, address string,
) (*dns.Msg, error) {
	conn, err := dialHealthcheckProxy(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	configuration := client.TLSConfig.Clone()
	if configuration.ServerName == "" {
		configuration.ServerName, _, _ = net.SplitHostPort(address)
	}
	secure := tls.Client(conn, configuration)
	if err := secure.HandshakeContext(ctx); err != nil {
		return nil, fmt.Errorf("healthcheck TLS handshake: %w", err)
	}
	response, _, err := client.ExchangeWithConnContext(ctx, query, &dns.Conn{Conn: secure})

	return response, err
}

func healthcheck(cmd *cobra.Command, args []string, client *dns.Client, endpoint healthcheckEndpoint) error {
	_ = args
	port, _ := cmd.Flags().GetUint16("port")
	bindIP, _ := cmd.Flags().GetString("bindip")

	// An explicitly given flag always wins; otherwise follow the loaded configuration.
	if !cmd.Flags().Changed("port") {
		port = dnsPort
	}

	if !cmd.Flags().Changed("bindip") {
		bindIP = dnsHost
	}

	m := new(dns.Msg)
	m.SetQuestion("healthcheck.brolly.", dns.TypeA)

	addr := net.JoinHostPort(bindIP, strconv.FormatUint(uint64(port), 10))
	var response *dns.Msg
	var err error
	switch {
	case endpoint.Scheme != "":
		target := endpoint
		target.Host = addr
		response, err = exchangeHealthcheckDoH(cmd.Context(), target, m, client.TLSConfig)
	case endpoint.proxyProtocol:
		response, err = exchangeHealthcheckProxyDNS(cmd.Context(), client, m, addr)
	default:
		response, _, err = client.Exchange(m, addr)
	}
	if err == nil && (response == nil || !response.Response || response.Id != m.Id || response.Opcode != m.Opcode ||
		len(response.Question) != 1 || !strings.EqualFold(response.Question[0].Name, m.Question[0].Name) ||
		response.Question[0].Qtype != m.Question[0].Qtype || response.Question[0].Qclass != m.Question[0].Qclass) {
		err = errors.New("healthcheck DNS response does not match the query")
	}
	if err == nil && response.Rcode != dns.RcodeSuccess {
		err = fmt.Errorf("DNS response: %s", dns.RcodeToString[response.Rcode])
	}

	if err == nil {
		fmt.Println("OK")
	} else {
		fmt.Println("NOT OK")

		return fmt.Errorf("healthcheck failed for %s: %w", addr, err)
	}

	return nil
}
