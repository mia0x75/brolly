package cmd

import (
	"fmt"
	"net"
	"strconv"

	"github.com/mia0x75/denyzer/config"
	"github.com/mia0x75/denyzer/log"
	"github.com/miekg/dns"
	"github.com/spf13/cobra"
)

const (
	defaultDNSPort   = 53
	defaultIPAddress = "127.0.0.1"
)

func NewHealthcheckCommand() *cobra.Command {
	network := "tcp"
	c := &cobra.Command{
		Use:   "healthcheck",
		Short: "performs healthcheck",
		// Load the configuration like every other subcommand, so the defaults below can
		// follow `ports.dns`. A missing or unusable config must not break the
		// healthcheck: it then keeps working with the flag defaults, exactly as before,
		// and logs why it can't use the config.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			_ = args

			cfg, err := initConfig()
			network = "tcp"
			if err != nil {
				log.Log().Warn(fmt.Sprintf("using the flag defaults: %v", err))
			} else if cfg.Ports.ProxyProtocol.Has(config.ProxyProtocolTypeDns) {
				network = "udp"
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return healthcheck(cmd, args, network)
		},
	}

	c.Flags().Uint16P("port", "p", defaultDNSPort, "denyzer port")
	c.Flags().StringP("bindip", "b", defaultIPAddress, "denyzer host binding ip address")

	return c
}

func healthcheck(cmd *cobra.Command, args []string, network string) error {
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

	c := new(dns.Client)
	c.Net = network
	m := new(dns.Msg)
	m.SetQuestion("healthcheck.denyzer.", dns.TypeA)

	addr := net.JoinHostPort(bindIP, strconv.FormatUint(uint64(port), 10))
	response, _, err := c.Exchange(m, addr)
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
