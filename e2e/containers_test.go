package e2e

import (
	"net"
	"slices"

	"github.com/mia0x75/brolly/config"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Brolly container configuration", func() {
	Describe("withDNSPort", func() {
		It("adds the e2e DNS port to a config without a ports section", func() {
			Expect(withDNSPort([]string{
				"upstreams:",
				"  groups:",
				"    default:",
				"      - moka1",
			})).Should(Equal([]string{
				"upstreams:",
				"  groups:",
				"    default:",
				"      - moka1",
				"ports:",
				"  dns: 1053",
			}))
		})

		It("adds the e2e DNS port to an existing ports section", func() {
			Expect(withDNSPort([]string{
				"ports:",
				"  http: 4000",
			})).Should(Equal([]string{
				"ports:",
				"  dns: 1053",
				"  http: 4000",
			}))
		})

		It("keeps a configured DNS port", func() {
			lines := []string{
				"ports:",
				"  dns: 4000",
				"  http: 4000",
			}

			Expect(withDNSPort(lines)).Should(Equal(lines))
		})

		It("keeps a configured DNS port in a ports section with other listeners", func() {
			lines := []string{
				"ports:",
				"  dns: 1053",
				"  tls: 8853",
				"  https: 8443",
				"  proxyProtocol: [tls, https]",
			}

			Expect(withDNSPort(lines)).Should(Equal(lines))
		})

		It("produces a config that loads with an unprivileged DNS port", func() {
			lines := withDNSPort([]string{
				"upstreams:",
				"  groups:",
				"    default:",
				"      - moka1",
			})

			cfg, err := config.LoadConfig(createTempFile(lines...), true)
			Expect(err).Should(Succeed())
			Expect(cfg.Ports.DNS).Should(Equal(config.ListenConfig{":1053"}))
			Expect(cfg.Ports.PrivilegedPorts()).Should(BeEmpty())
		})
	})

	Describe("buildBrollyContainerRequest", func() {
		It("does not publish the HTTP/3 UDP port unless HTTP/3 is enabled", func() {
			confFile := createTempFile(withDNSPort([]string{
				"upstreams:",
				"  groups:",
				"    default:",
				"      - moka1",
			})...)
			cfg, err := config.LoadConfig(confFile, true)
			Expect(err).Should(Succeed())
			Expect(cfg.HTTP3.Enable).Should(BeFalse())

			req := buildBrollyContainerRequest(confFile)

			Expect(req.ExposedPorts).ShouldNot(ContainElement("4000/udp"))
		})

		It("publishes every listener the readiness probe maps", func() {
			// checkBrollyReadiness resolves each configured HTTP/HTTPS/admin
			// listener through MappedPort, which only knows published ports.
			confFile := createTempFile(proxyProtocolBrollyConfig(""))
			cfg, err := config.LoadConfig(confFile, true)
			Expect(err).Should(Succeed())

			req := buildBrollyContainerRequest(confFile)

			listeners := slices.Concat(cfg.Ports.HTTP, cfg.Ports.HTTPS, cfg.Ports.Admin)
			Expect(listeners).ShouldNot(BeEmpty())
			for _, address := range listeners {
				_, port, err := net.SplitHostPort(address)
				Expect(err).Should(Succeed())
				Expect(req.ExposedPorts).Should(ContainElement(port+"/tcp"), "listener %s", address)
			}
		})
	})
})
