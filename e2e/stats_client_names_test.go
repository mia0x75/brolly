package e2e

import (
	"context"
	"net"

	"github.com/mia0x75/brolly/api"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/testcontainers/testcontainers-go"
)

// Queries that brolly answers on its own above the client-name lookup (a filtered query type,
// a non-FQDN name) must be attributed to the same client as every other query of that client.
// Otherwise, the statistics count them under the raw client IP and the same client appears
// twice in the top-clients list: once by name, once by IP.
//
// The client identity is pinned with ecs.useAsClient: the connecting
// test client is some docker network address, never 10.0.0.1, so a query can only be counted
// as "ecsclient" if the ECS subnet was adopted as the client and its name was resolved - for
// filtered and non-FQDN queries alike.
var _ = Describe("Statistics client identity", func() {
	var (
		e2eNet *testcontainers.DockerNetwork
		brolly testcontainers.Container
		err    error
	)

	BeforeEach(func(ctx context.Context) {
		e2eNet = getRandomNetwork(ctx)

		_, err = createDNSMokkaContainer(ctx, "moka", e2eNet,
			`A example.com/NOERROR("A 1.2.3.4 300")`)
		Expect(err).Should(Succeed())

		brolly, err = createBrollyContainerFromString(ctx, e2eNet, dedent(`
			log:
			  level: warn
			upstreams:
			  groups:
			    default:
			      - moka
			clientLookup:
			  clients:
			    ecsclient:
			      - 10.0.0.1
			ecs:
			  useAsClient: true
			filtering:
			  queryTypes:
			    - AAAA
			fqdnOnly:
			  enable: true
			statistics:
			  enable: true
			ports:
			  admin: 4000
			`))
		Expect(err).Should(Succeed())
	})

	It("counts filtered and non-FQDN queries under the client name, not the client IP",
		func(ctx context.Context) {
			host, port, err := getContainerHostPort(ctx, brolly, "4000/tcp")
			Expect(err).Should(Succeed())
			baseURL := "https://" + net.JoinHostPort(host, port)
			client, err := newManagementClient(ctx, baseURL)
			Expect(err).Should(Succeed())
			statsURL := baseURL + "/api/stats"

			ecsQuery := func(question string, qType dns.Type) (*dns.Msg, error) {
				msg := util.NewMsgWithQuestion(question, qType)
				addECSOption(msg, net.ParseIP("10.0.0.1"))

				return doDNSRequest(ctx, brolly, msg)
			}

			By("sending a query brolly forwards upstream", func() {
				Expect(ecsQuery("example.com.", A)).Should(BeDNSRecord("example.com.", A, "1.2.3.4"))
			})

			By("sending a query the filtering resolver answers", func() {
				resp, err := ecsQuery("example.com.", AAAA)
				Expect(err).Should(Succeed())
				Expect(resp.Rcode).Should(Equal(dns.RcodeSuccess))
				Expect(resp.Answer).Should(BeEmpty())
			})

			By("sending a query the fqdnOnly resolver answers", func() {
				// brolly answers NOTFQDN with a message that carries neither the request id nor
				// the question section, which the DNS client rejects as an id mismatch (the
				// fqdnOnly e2e test tolerates the same error). The query still reaches brolly
				// and is counted, which is what this test is about.
				resp, err := ecsQuery("myserver.", A)
				if err == nil {
					Expect(resp.Rcode).Should(Equal(dns.RcodeNameError))
				}
			})

			By("reading /api/stats (collection is async, so poll)", func() {
				Eventually(func(g Gomega) {
					res := fetchStats(ctx, g, client, statsURL)
					g.Expect(res.Summary.Queries).Should(BeNumerically("==", 3))
					// all three queries are attributed to the one client, none to its IP
					g.Expect(res.TopClients).Should(ConsistOf(api.ApiNameCount{Name: "ecsclient", Count: 3}))
				}, "30s", "500ms").Should(Succeed())
			})
		})
})
