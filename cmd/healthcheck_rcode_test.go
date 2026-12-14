package cmd

import (
	"net"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestHealthcheckRequiresSuccessfulDNSResponse(t *testing.T) {
	for _, code := range []int{dns.RcodeSuccess, dns.RcodeRefused, dns.RcodeServerFailure} {
		t.Run(dns.RcodeToString[code], func(t *testing.T) {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			started, stopped := make(chan struct{}), make(chan error, 1)
			server := &dns.Server{
				Listener: listener, NotifyStartedFunc: func() { close(started) },
				Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
					if err := w.WriteMsg(new(dns.Msg).SetRcode(req, code)); err != nil {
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
			host, port, err := net.SplitHostPort(listener.Addr().String())
			require.NoError(t, err)
			command := NewHealthcheckCommand()
			require.NoError(t, command.Flags().Set("port", port))
			require.NoError(t, command.Flags().Set("bindip", host))
			err = healthcheck(command, nil, &dns.Client{Net: "tcp"}, healthcheckEndpoint{})
			if code == dns.RcodeSuccess {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, dns.RcodeToString[code])
			}
		})
	}
}
