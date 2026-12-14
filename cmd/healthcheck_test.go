package cmd

import (
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestHealthcheckTLSOnly(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	certificateServer := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := certificateServer.TLS.Certificates[0]
	certificateServer.Close()
	generated, err := util.TLSGenerateSelfSignedCert([]string{"brolly.invalid", "*"})
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		trusted   bool
		generated bool
		pinServer bool
		wildcard  bool
		override  bool
		bindHost  string
		rcode     int
		editReply func(*dns.Msg)
		wantError string
	}{
		{name: "configured TLS listener", trusted: true},
		{name: "configured certificate identity on wildcard listener", trusted: true, generated: true, pinServer: true, wildcard: true},
		{name: "explicit host and port override TLS listener", trusted: true, override: true},
		{name: "runtime generated certificate on loopback", generated: true},
		{name: "runtime generated certificate on wildcard listener", generated: true, wildcard: true},
		{name: "runtime generated certificate with explicit loopback flags", generated: true, override: true},
		{name: "configured certificate does not trust a different certificate", trusted: true, generated: true, wantError: "certificate"},
		{name: "hostname flag does not inherit loopback verification policy", generated: true, bindHost: "localhost", wantError: "certificate"},
		{name: "TLS DNS response must be successful", generated: true, rcode: dns.RcodeRefused, wantError: "REFUSED"},
		{name: "TLS query echo is not a response", generated: true, editReply: func(m *dns.Msg) { m.Response = false }, wantError: "does not match"},
		{name: "TLS reply opcode must match", generated: true, editReply: func(m *dns.Msg) { m.Opcode = dns.OpcodeStatus }, wantError: "does not match"},
		{name: "TLS reply question must match", generated: true, editReply: func(m *dns.Msg) { m.Question[0].Name = "unrelated.example." }, wantError: "does not match"},
		{name: "TLS reply type must match", generated: true, editReply: func(m *dns.Msg) { m.Question[0].Qtype = dns.TypeAAAA }, wantError: "does not match"},
		{name: "TLS reply class must match", generated: true, editReply: func(m *dns.Msg) { m.Question[0].Qclass = dns.ClassCHAOS }, wantError: "does not match"},
	} {
		if tc.editReply == nil {
			tc.editReply = func(*dns.Msg) {}
		}
		t.Run(tc.name, func(t *testing.T) {
			serverCertificate := certificate
			if tc.generated {
				serverCertificate = generated
			}
			listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
				MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{serverCertificate},
			})
			require.NoError(t, err)
			started, stopped := make(chan struct{}), make(chan error, 1)
			server := &dns.Server{
				Listener: listener, NotifyStartedFunc: func() { close(started) },
				Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
					reply := new(dns.Msg).SetRcode(req, tc.rcode)
					tc.editReply(reply)
					if err := w.WriteMsg(reply); err != nil {
						t.Error(err)
					}
				}),
			}
			go func() { stopped <- server.ActivateAndServe() }()
			<-started
			t.Cleanup(func() {
				require.NoError(t, server.Shutdown())
				require.NoError(t, <-stopped)
			})
			configuredAddress := listener.Addr().String()
			if tc.wildcard {
				_, port, err := net.SplitHostPort(configuredAddress)
				require.NoError(t, err)
				configuredAddress = ":" + port
			}
			args := []string{"healthcheck"}
			if tc.override {
				host, port, err := net.SplitHostPort(configuredAddress)
				require.NoError(t, err)
				args = append(args, "--bindip", host, "--port", port)
				configuredAddress = "192.0.2.1:853"
			}
			if tc.bindHost != "" {
				args = append(args, "--bindip", tc.bindHost)
			}
			body := fmt.Sprintf("upstreams: {groups: {default: [192.0.2.53]}}\nports: {dns: [], tls: '%s'}\n", configuredAddress)
			if tc.trusted {
				certificatePath := filepath.Join(t.TempDir(), "certificate.crt")
				pinned := certificate
				if tc.pinServer {
					pinned = serverCertificate
				}
				data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pinned.Certificate[0]})
				require.NoError(t, os.WriteFile(certificatePath, data, 0o600))
				body += fmt.Sprintf("certFile: %q\n", certificatePath)
			}
			path := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			command := NewRootCommand()
			command.SetArgs(append(args, "--config", path))
			err = command.Execute()
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

var _ = Describe("Healthcheck command", func() {
	Describe("Call healthcheck command", func() {
		It("should fail", func() {
			c := NewHealthcheckCommand()
			c.SetArgs([]string{"-p", "533"})

			err := c.Execute()

			Expect(err).Should(HaveOccurred())
		})

		It("should fail", func() {
			c := NewHealthcheckCommand()
			c.SetArgs([]string{"-b", "127.0.2.9"})

			err := c.Execute()

			Expect(err).Should(HaveOccurred())
		})

		It("should succeed", func() {
			ip := "127.0.0.1"
			hostPort := helpertest.GetHostPort(ip, 65100)
			port := helpertest.GetStringPort(65100)
			srv := createMockServer(hostPort)
			go func() {
				defer GinkgoRecover()
				err := srv.ListenAndServe()
				Expect(err).Should(Succeed())
			}()

			Eventually(func() error {
				c := NewHealthcheckCommand()
				c.SetArgs([]string{"-p", port, "-b", ip})

				return c.Execute()
			}, "1s").Should(Succeed())
		})
	})
})

func createMockServer(hostPort string) *dns.Server {
	res := &dns.Server{
		Addr:    hostPort,
		Net:     "tcp",
		Handler: dns.NewServeMux(),
		NotifyStartedFunc: func() {
			fmt.Printf("Mock healthcheck server is up: %s\n", hostPort)
		},
	}

	th := res.Handler.(*dns.ServeMux)
	th.HandleFunc("healthcheck.brolly", func(w dns.ResponseWriter, request *dns.Msg) {
		resp := new(dns.Msg)
		resp.SetReply(request)
		resp.Rcode = dns.RcodeSuccess

		err := w.WriteMsg(resp)
		Expect(err).Should(Succeed())
	})

	DeferCleanup(res.Shutdown)

	return res
}
