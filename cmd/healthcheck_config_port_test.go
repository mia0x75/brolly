package cmd

import (
	"log/slog"
	"net"
	"os"
	"path/filepath"

	"github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/log"
	"github.com/miekg/dns"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// unusedPort is a port that no test server listens on. It is used to point a
// configuration at a dead end, so that a command line flag can be shown to
// take precedence over the configured port.
const unusedPort = "65199"

// The Docker image runs `brolly healthcheck` without flags. It must use `ports.dns`
// from the config rather than defaulting to port 53, so a container listening on a
// different DNS port is not incorrectly reported unhealthy.
var _ = Describe("Healthcheck derives the port from the config", func() {
	var cfgFile string

	writeConfig := func(body string) {
		dir := GinkgoT().TempDir()
		cfgFile = filepath.Join(dir, "config.yml")
		Expect(os.WriteFile(cfgFile, []byte(body), 0o600)).Should(Succeed())

		GinkgoT().Setenv("BROLLY_CONFIG_FILE", cfgFile)

		// initConfig() only consults the env var while configPath is still the default.
		old := configPath
		configPath = defaultConfigPath
		DeferCleanup(func() { configPath = old })
	}

	It("probes the DNS port from ports.dns when no flag is given", func() {
		ip := "127.0.0.1"
		port := helpertest.GetStringPort(65111)
		hostPort := helpertest.GetHostPort(ip, 65111)

		srv := createMockServer(hostPort)
		go func() {
			defer GinkgoRecover()
			Expect(srv.ListenAndServe()).Should(Succeed())
		}()

		writeConfig("ports:\n  dns: " + port + "\nupstreams:\n  groups:\n    default:\n      - 1.1.1.1\n")

		Eventually(func() error {
			c := NewHealthcheckCommand()
			c.SetArgs([]string{})

			return c.Execute()
		}, "2s").Should(Succeed())
	})

	It("uses ordinary UDP when TCP DNS requires a PROXY header", func() {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		Expect(err).Should(Succeed())
		srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
			Expect(w.WriteMsg(new(dns.Msg).SetReply(req))).Should(Succeed())
		})}
		DeferCleanup(srv.Shutdown)
		started := make(chan struct{})
		srv.NotifyStartedFunc = func() { close(started) }
		go func() {
			defer GinkgoRecover()
			Expect(srv.ActivateAndServe()).Should(Succeed())
		}()
		<-started
		writeConfig("ports:\n  dns: " + pc.LocalAddr().String() + "\n  proxyProtocol: [dns]\nupstreams:\n  groups:\n    default: [192.0.2.53]\n")
		command := NewHealthcheckCommand()
		command.SetArgs([]string{})
		Expect(command.Execute()).Should(Succeed())
	})

	It("still lets an explicit --port win over the config", func() {
		ip := "127.0.0.1"
		port := helpertest.GetStringPort(65112)
		hostPort := helpertest.GetHostPort(ip, 65112)

		srv := createMockServer(hostPort)
		go func() {
			defer GinkgoRecover()
			Expect(srv.ListenAndServe()).Should(Succeed())
		}()

		// Config points somewhere nothing is listening; the flag must take precedence.
		writeConfig("ports:\n  dns: " + unusedPort + "\nupstreams:\n  groups:\n    default:\n      - 1.1.1.1\n")

		Eventually(func() error {
			c := NewHealthcheckCommand()
			c.SetArgs([]string{"-p", port, "-b", ip})

			return c.Execute()
		}, "2s").Should(Succeed())
	})

	It("keeps working when no config file exists at all", func() {
		ip := "127.0.0.1"
		port := helpertest.GetStringPort(65114)
		hostPort := helpertest.GetHostPort(ip, 65114)

		srv := createMockServer(hostPort)
		go func() {
			defer GinkgoRecover()
			Expect(srv.ListenAndServe()).Should(Succeed())
		}()

		GinkgoT().Setenv("BROLLY_CONFIG_FILE", filepath.Join(GinkgoT().TempDir(), "does-not-exist.yml"))
		old := configPath
		configPath = defaultConfigPath
		DeferCleanup(func() { configPath = old })

		Eventually(func() error {
			c := NewHealthcheckCommand()
			c.SetArgs([]string{"-p", port, "-b", ip})

			return c.Execute()
		}, "2s").Should(Succeed())
	})

	It("keeps working and logs why when the config is invalid", func() {
		hook, cleanup := log.Capture(log.Log())
		DeferCleanup(cleanup)

		ip := "127.0.0.1"
		port := helpertest.GetStringPort(65116)
		hostPort := helpertest.GetHostPort(ip, 65116)

		srv := createMockServer(hostPort)
		go func() {
			defer GinkgoRecover()
			Expect(srv.ListenAndServe()).Should(Succeed())
		}()

		writeConfig("rateLimit:\n  enable: true\nupstreams:\n  groups:\n    default:\n      - 1.1.1.1\n")

		Eventually(func() error {
			c := NewHealthcheckCommand()
			c.SetArgs([]string{"-p", port, "-b", ip})

			return c.Execute()
		}, "2s").Should(Succeed())

		Expect(hook.Records()).Should(ContainElement(SatisfyAll(
			HaveField("Level", slog.LevelWarn),
			HaveField("Message", ContainSubstring("rate must be > 0 when enabled")),
		)))
	})
})
