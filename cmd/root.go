package cmd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mia0x75/brolly/api"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/spf13/cobra"
)

//nolint:gochecknoglobals
var (
	configPath string
	apiHost    string
	apiPort    uint16
	dnsHost    = defaultIPAddress
	dnsPort    = uint16(defaultDNSPort)
)

const (
	defaultPort         = 4000
	defaultHost         = "localhost"
	defaultConfigPath   = "./config.yml"
	configFileEnvVar    = "BROLLY_CONFIG_FILE"
	configFileEnvVarOld = "CONFIG_FILE"
	apiRequestTimeout   = 10 * time.Second
)

// NewRootCommand creates a new root cli command instance
func NewRootCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "brolly",
		Short: "brolly is a DNS proxy ",
		Long: `A fast and configurable DNS Proxy
and ad-blocker for local network.

Complete documentation is available at https://github.com/mia0x75/brolly`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return newServeCommand().RunE(cmd, args)
		},
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			return resolveConfigPath(cmd)
		},
	}

	c.PersistentFlags().StringVarP(&configPath, "config", "c", defaultConfigPath, "path to config file or folder")
	c.PersistentFlags().StringVar(&apiHost, "apiHost", defaultHost, "host of brolly (API). Default overridden by config and CLI.") //nolint:lll
	c.PersistentFlags().Uint16Var(&apiPort, "apiPort", defaultPort, "port of brolly (API). Default overridden by config and CLI.") //nolint:lll
	c.PersistentFlags().Bool("insecure", false, "skip HTTPS certificate verification for the management API")

	serveCommand := newServeCommand()
	serveCommand.PreRunE = c.PreRunE
	c.AddCommand(newRefreshCommand(),
		NewQueryCommand(),
		NewVersionCommand(),
		serveCommand,
		newBlockingCommand(),
		NewListsCommand(),
		newStatsCommand(),
		NewHealthcheckCommand(),
		newCacheCommand(),
		newAuthCommand(),
		NewValidateCommand())

	return c
}

func apiURL() string {
	return fmt.Sprintf("https://%s%s", net.JoinHostPort(apiHost, strconv.Itoa(int(apiPort))), "/api")
}

// managementClient shares one configured HTTP client between generated and
// hand-written management API requests.
type managementClient struct {
	*api.ClientWithResponses

	httpClient *http.Client
	baseURL    string
}

// newAPIClient creates a management client with the configured URL.
func newAPIClient(cmd *cobra.Command) (*managementClient, error) {
	insecure, _ := cmd.Root().PersistentFlags().GetBool("insecure")
	httpClient, err := newManagementHTTPClient(insecure)
	if err != nil {
		return nil, err
	}
	baseURL := apiURL()
	client, err := api.NewClientWithResponses(baseURL, api.WithHTTPClient(httpClient),
		api.WithRequestEditorFn(authorizeAPIRequest))
	if err != nil {
		return nil, fmt.Errorf("can't create client: %w", err)
	}

	return &managementClient{ClientWithResponses: client, httpClient: httpClient, baseURL: baseURL}, nil
}

func newManagementHTTPClient(insecure bool) (*http.Client, error) {
	client := &http.Client{
		Timeout:       apiRequestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		if insecure {
			return nil, errors.New("can't configure insecure TLS for the current HTTP transport")
		}
		client.Transport = http.DefaultTransport

		return client, nil
	}
	transport = transport.Clone()
	transport.Proxy = nil
	transport.DialContext = dialLocalManagement
	if insecure {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		if transport.TLSClientConfig != nil {
			tlsConfig = transport.TLSClientConfig.Clone()
		}
		// #nosec G402 -- certificate verification is disabled only after explicit --insecure opt-in.
		tlsConfig.InsecureSkipVerify = true
		transport.TLSClientConfig = tlsConfig
	}
	client.Transport = transport

	return client, nil
}

func dialLocalManagement(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("invalid local management address: %w", err)
	}
	dial := (&net.Dialer{}).DialContext
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsLoopback() {
			return nil, errors.New("management connection must use a loopback IP address")
		}

		return dial(ctx, network, address)
	}
	if !strings.EqualFold(host, "localhost") {
		return nil, errors.New("management connection must use localhost or a loopback IP address")
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("can't resolve localhost: %w", err)
	}
	for _, resolved := range addresses {
		if !resolved.IP.IsLoopback() {
			continue
		}
		connection, err := dial(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		if err == nil {
			return connection, nil
		}
	}

	return nil, errors.New("localhost did not resolve to a reachable loopback address")
}

func authorizeAPIRequest(ctx context.Context, request *http.Request) error {
	if session, ok := ctx.Value(managementSessionKey{}).(*managementSession); ok && session.token != "" {
		request.Header.Set("Authorization", "Bearer "+session.token)
	}

	return nil
}

func initConfigPreRun(cmd *cobra.Command, _ []string) error {
	_, err := initializeConfig(cmd)

	return err
}

func initializeConfig(cmd *cobra.Command) (*config.Config, error) {
	if err := resolveConfigPath(cmd); err != nil {
		return nil, err
	}
	host, port := apiHost, apiPort
	cfg, err := initConfig()
	if err != nil {
		return nil, err
	}
	hostChanged := cmd.Flags().Changed("apiHost")
	portChanged := cmd.Flags().Changed("apiPort")
	if hostChanged {
		apiHost = host
	}
	if portChanged {
		apiPort = port
	}
	if len(cfg.Ports.Admin) == 0 && !hostChanged && !portChanged {
		return nil, errors.New("ports.admin is not configured")
	}

	return cfg, nil
}

func initConfig() (*config.Config, error) {
	cfg, err := loadConfig(false, func(cfg *config.Config) {
		logCfg := commandLogConfig(cfg)

		log.Configure(&logCfg)
	})
	if err != nil {
		return nil, fmt.Errorf("unable to load configuration file '%s': %w", configPath, err)
	}

	return cfg, nil
}

// commandLogConfig keeps command results visible in the terminal, including when
// server logging is quieter than INFO or targets syslog.
func commandLogConfig(cfg *config.Config) log.Config {
	logCfg := cfg.Log
	if logCfg.Target == log.TargetTypeSyslog {
		logCfg.Target = log.TargetTypeStdout
	}
	logCfg.Level = min(logCfg.Level, log.Level(slog.LevelInfo))

	return logCfg
}

// loadConfig loads the config, sets up logging with configure, then logs what loading
// the config logged, so that follows the config's log settings too. If the config
// can't be used, that is logged as logging was set up before.
func loadConfig(mandatory bool, configure func(*config.Config)) (*config.Config, error) {
	if err := resolveConfigPath(nil); err != nil {
		return nil, err
	}

	loaded := log.NewBuffer()

	// on return, so after configure, and also if loading the config panics
	defer func() { loaded.Replay(log.Log()) }()

	cfg, err := config.LoadConfigWithLogger(loaded.Logger(), configPath, mandatory)
	if err == nil {
		// reject a listen address the commands can't parse
		err = setListenAddresses(cfg.Ports)
	}

	if err != nil {
		return nil, err
	}

	configure(cfg)

	return cfg, nil
}

// An absolute selected path prevents subsequent loads from reapplying environment defaults.
func resolveConfigPath(cmd *cobra.Command) error {
	if (cmd == nil || !cmd.Flags().Changed("config")) && configPath == defaultConfigPath {
		val, present := os.LookupEnv(configFileEnvVar)
		if present {
			configPath = val
		} else {
			val, present = os.LookupEnv(configFileEnvVarOld)
			if present {
				configPath = val
			}
		}
	}
	if configPath == "" {
		return errors.New("configuration path is empty")
	}
	path, err := filepath.Abs(configPath)
	if err != nil {
		return fmt.Errorf("can't resolve configuration path: %w", err)
	}
	configPath = path

	return nil
}

// setListenAddresses points the commands at the first management and DNS listen addresses.
func setListenAddresses(ports config.Ports) error {
	if len(ports.Admin) != 0 {
		host, port, err := splitListenAddress(ports.Admin[0])
		if err != nil {
			return fmt.Errorf("can't parse management listen address '%s': %w", ports.Admin[0], err)
		}

		// An entry without a host (e.g. ":4004" or "4004") means "all
		// interfaces" for the server, but the CLI must connect somewhere:
		// default to localhost. A wildcard host (0.0.0.0/::) is not dialable.
		if host == "" || (net.ParseIP(host) != nil && net.ParseIP(host).IsUnspecified()) {
			apiHost = defaultHost
		} else {
			apiHost = host
		}

		apiPort = port
	}

	if len(ports.DNS) != 0 {
		host, port, err := splitListenAddress(ports.DNS[0])
		if err != nil {
			return fmt.Errorf("can't parse DNS listen address '%s': %w", ports.DNS[0], err)
		}

		if host != "" {
			if ip := net.ParseIP(host); ip == nil || !ip.IsUnspecified() {
				dnsHost = host
			}
		}

		dnsPort = port
	}

	return nil
}

// splitListenAddress splits a `ports.*` entry into host and port. Entries are normalized
// to ":port" when no host is given, so an empty host means "all interfaces".
func splitListenAddress(addr string) (host string, port uint16, err error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		// Not a host:port pair - treat the whole value as a port.
		host, portStr = "", addr
	}

	port, err = config.ConvertPort(portStr)
	if err != nil {
		return "", 0, fmt.Errorf("can't convert port '%s' to number (1 - 65535): %w", portStr, err)
	}

	return host, port, nil
}

// Execute starts the command
func Execute() {
	if err := NewRootCommand().Execute(); err != nil {
		os.Exit(1)
	}
}

type codeWithStatus interface {
	StatusCode() int
	Status() string
}

func printOkOrError(resp codeWithStatus) error {
	if resp.StatusCode() == http.StatusOK {
		log.Log().Info("OK")
	} else {
		return fmt.Errorf("response NOK, %s", resp.Status())
	}

	return nil
}
