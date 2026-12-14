package cmd

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mia0x75/brolly/log"
	"github.com/miekg/dns"
	"github.com/pires/go-proxyproto"
	"github.com/stretchr/testify/require"
)

func TestHealthcheckProxyOnlyListeners(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	certificates := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := certificates.TLS.Certificates[0]
	certificates.Close()
	for _, protocol := range []string{"http", "https", "tls"} {
		t.Run(protocol, func(t *testing.T) {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
			require.NoError(t, err)
			var wrapped net.Listener = &proxyproto.Listener{
				Listener: listener,
				ConnPolicy: func(proxyproto.ConnPolicyOptions) (proxyproto.Policy, error) {
					return proxyproto.REQUIRE, nil
				},
			}
			if protocol != "http" {
				wrapped = tls.NewListener(wrapped, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}})
			}
			var requests atomic.Int32
			if protocol == "tls" {
				started, stopped := make(chan struct{}), make(chan error, 1)
				server := &dns.Server{
					Listener: wrapped, NotifyStartedFunc: func() { close(started) },
					Handler: dns.HandlerFunc(func(w dns.ResponseWriter, request *dns.Msg) {
						requests.Add(1)
						if err := w.WriteMsg(new(dns.Msg).SetReply(request)); err != nil {
							t.Error(err)
						}
					}),
				}
				go func() { stopped <- server.ActivateAndServe() }()
				<-started
				t.Cleanup(func() { require.NoError(t, server.Shutdown()); require.NoError(t, <-stopped) })
			} else {
				server := &http.Server{
					Handler:           healthcheckDoHHandler(t, healthcheckDoHCase{}, "/dns-query", "", &requests),
					ReadHeaderTimeout: time.Second,
				}
				done := make(chan error, 1)
				go func() { done <- server.Serve(wrapped) }()
				t.Cleanup(func() {
					require.NoError(t, server.Close())
					require.ErrorIs(t, <-done, http.ErrServerClosed)
				})
			}
			configuration := fmt.Sprintf("upstreams: {groups: {default: [192.0.2.53]}}\nports:\n  dns: []\n  %s: '%s'\n  proxyProtocol: [%s]\n", protocol, listener.Addr(), protocol)
			configFile := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(configFile, []byte(configuration), 0o600))
			command := NewRootCommand()
			command.SetOut(io.Discard)
			command.SetErr(io.Discard)
			command.SetArgs([]string{"healthcheck", "--config", configFile})
			require.NoError(t, command.Execute())
			require.EqualValues(t, 1, requests.Load())
		})
	}
}
