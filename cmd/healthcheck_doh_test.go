package cmd

import (
	"bytes"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mia0x75/brolly/log"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type healthcheckDoHCase struct {
	name      string
	tls       bool
	pin       bool
	override  bool
	custom    bool
	status    int
	rcode     int
	malformed bool
	wrongID   bool
	wrongName bool
	mediaType string
	noReply   bool
	tooLarge  bool
	redirect  bool
	wantError string
}

func TestHealthcheckDoHOnly(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	t.Setenv("BROLLY_API_TOKEN", "MOCK_TOKEN")
	for _, tc := range []healthcheckDoHCase{
		{name: "HTTP only"},
		{name: "HTTPS with configured certificate", tls: true, pin: true},
		{name: "HTTPS with ephemeral local certificate", tls: true},
		{name: "custom DoH path", custom: true},
		{name: "explicit host and port", tls: true, override: true},
		{name: "HTTP error", status: http.StatusServiceUnavailable, wantError: "503"},
		{name: "DNS refused", rcode: dns.RcodeRefused, wantError: "REFUSED"},
		{name: "malformed DNS message", malformed: true, wantError: "DNS"},
		{name: "mismatched DNS response", wrongID: true, wantError: "does not match"},
		{name: "unrelated DNS question", wrongName: true, wantError: "does not match"},
		{name: "wrong DNS content type", mediaType: "text/plain", wantError: "not a DNS message"},
		{name: "query is not a response", noReply: true, wantError: "does not match"},
		{name: "oversized DNS response", tooLarge: true, wantError: "too large"},
		{name: "redirect is not followed", redirect: true, wantError: "302"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests, redirected atomic.Int32
			redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirected.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(redirectTarget.Close)
			path := "/dns-query"
			if tc.custom {
				path = "/probe-dns"
			}
			handler := healthcheckDoHHandler(t, tc, path, redirectTarget.URL, &requests)
			var listener *httptest.Server
			scheme := "http"
			if tc.tls {
				listener = httptest.NewTLSServer(handler)
				scheme = "https"
			} else {
				listener = httptest.NewServer(handler)
			}
			t.Cleanup(listener.Close)
			address := strings.TrimPrefix(listener.URL, scheme+"://")
			args := []string{"healthcheck"}
			if tc.override {
				host, port, err := net.SplitHostPort(address)
				require.NoError(t, err)
				args = append(args, "--bindip", host, "--port", port)
				address = "192.0.2.1:853"
			}
			body := fmt.Sprintf("upstreams: {groups: {default: [192.0.2.53]}}\nports:\n  dns: []\n  %s: '%s'\n", scheme, address)
			if tc.custom {
				body += "  dohPath: " + path + "\n"
			}
			if tc.pin {
				certificatePath := filepath.Join(t.TempDir(), "certificate.crt")
				certificate := listener.TLS.Certificates[0].Certificate[0]
				require.NoError(t, os.WriteFile(certificatePath,
					pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}), 0o600))
				body += fmt.Sprintf("certFile: %q\n", certificatePath)
			}
			configFile := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(configFile, []byte(body), 0o600))
			command := NewRootCommand()
			command.SetOut(io.Discard)
			command.SetErr(io.Discard)
			command.SetArgs(append(args, "--config", configFile))
			err := command.Execute()
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, int32(1), requests.Load())
			require.Zero(t, redirected.Load())
		})
	}
}

func healthcheckDoHHandler(
	t *testing.T, tc healthcheckDoHCase, path, redirectTarget string, requests *atomic.Int32,
) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		assert.Equal(t, http.MethodPost, request.Method)
		assert.Equal(t, path, request.URL.Path)
		assert.Equal(t, "application/dns-message", request.Header.Get("Content-Type"))
		assert.Empty(t, request.Header.Get("Authorization"))
		assert.Empty(t, request.Header.Get("Cookie"))
		if tc.redirect {
			http.Redirect(w, request, redirectTarget, http.StatusFound)

			return
		}
		if tc.status != 0 {
			w.WriteHeader(tc.status)

			return
		}
		wire, err := io.ReadAll(request.Body)
		if !assert.NoError(t, err) {
			return
		}
		message := new(dns.Msg)
		if !assert.NoError(t, message.Unpack(wire)) {
			return
		}
		assert.Equal(t, []dns.Question{{Name: "healthcheck.brolly.", Qtype: dns.TypeA, Qclass: dns.ClassINET}}, message.Question)
		reply := new(dns.Msg).SetRcode(message, tc.rcode)
		if tc.wrongID {
			reply.Id++
		}
		if tc.wrongName {
			reply.Question[0].Name = "other.example."
		}
		if tc.noReply {
			reply.Response = false
		}
		wire, err = reply.Pack()
		if !assert.NoError(t, err) {
			return
		}
		if tc.malformed {
			wire = []byte("invalid DNS message")
		}
		if tc.tooLarge {
			wire = bytes.Repeat([]byte{0}, dns.MaxMsgSize+1)
		}
		mediaType := tc.mediaType
		if mediaType == "" {
			mediaType = "application/dns-message"
		}
		w.Header().Set("Content-Type", mediaType)
		_, _ = w.Write(wire)
	})
}
