package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loginTestConfig(t *testing.T, authenticated bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	data := "ports: {admin: '127.0.0.1:4000'}\nlog: {level: error}\n"
	if authenticated {
		data += "auth:\n  username: MOCK_ADMIN\n  passwordHash: '$argon2id$v=19$m=65536,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'\n"
	}
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	return path
}

func TestLoginRequestCancellationAndTimeout(t *testing.T) {
	for _, name := range []string{"timeout", "cancelled", "deadline"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				original := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = original })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if name == "deadline" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, time.Millisecond)
					defer stop()
				}
				http.DefaultTransport = managementRoundTrip(func(request *http.Request) (*http.Response, error) {
					if name == "cancelled" {
						cancel()
					}
					<-request.Context().Done()

					return nil, request.Context().Err()
				})
				client, err := newAPIClient(&cobra.Command{})
				require.NoError(t, err)
				start := time.Now()
				_, err = client.login(ctx, "MOCK_ADMIN", []byte("MOCK_PASSWORD"))
				if name == "cancelled" {
					require.ErrorIs(t, err, context.Canceled)
					assert.Zero(t, time.Since(start))
				} else {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					assert.Less(t, time.Since(start), 30*time.Second)
				}
			})
		})
	}
}

func TestLoginRequestBufferIsCleared(t *testing.T) {
	username := strings.Repeat("x", config.MaxUsernameBytes)
	password := bytes.Repeat([]byte{0}, auth.MaxPasswordBytes)
	defer clear(password)
	var getBody func() (io.ReadCloser, error)
	client := &managementClient{
		baseURL: "https://localhost/api",
		httpClient: &http.Client{Transport: managementRoundTrip(func(request *http.Request) (*http.Response, error) {
			getBody = request.GetBody
			var body struct {
				Username string `json:"username"`
				Password string `json:"password"`
			}
			require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
			assert.Equal(t, username, body.Username)
			assert.Equal(t, string(password), body.Password)

			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"token":"MOCK_TOKEN"}`)),
			}, nil
		})},
	}
	_, err := client.login(t.Context(), username, password)
	require.NoError(t, err)
	require.NotNil(t, getBody)
	body, err := getBody()
	require.NoError(t, err)
	defer body.Close()
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.NotEmpty(t, data)
	assert.Equal(t, make([]byte, len(data)), data, "the request must release its password buffer")
}

func TestManagementSessionDoesNotEscapeCommand(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	var logins atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/login" {
			logins.Add(1)
			_, _ = io.WriteString(w, `{"token":"MOCK_TOKEN"}`)

			return
		}
		if r.URL.Path == "/api/logout" {
			w.WriteHeader(http.StatusNoContent)

			return
		}
		_, _ = io.WriteString(w, `{"enabled":true}`)
	}))
	defer server.Close()
	cmd := loginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n", "blocking", "status", "--password-stdin")
	leaf, err := cmd.ExecuteC()
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/blocking/status", nil)
	require.NoError(t, authorizeAPIRequest(leaf.Context(), request))
	assert.Empty(t, request.Header.Get("Authorization"), "completed commands must release their session")
	cmd.SetIn(strings.NewReader("MOCK_PASSWORD\n"))
	require.NoError(t, cmd.Execute())
	assert.EqualValues(t, 2, logins.Load(), "each execution must log in independently")
	other := loginTestCommand(t, server, loginTestConfig(t, false), "", "blocking", "status")
	require.NoError(t, other.Execute())
	assert.EqualValues(t, 2, logins.Load())
}

func TestManagementLoginResponseErrors(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	path := loginTestConfig(t, true)
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "wrong password", status: 401, body: "MOCK_PASSWORD MOCK_TOKEN"},
		{name: "limited", status: 429, body: "MOCK_PASSWORD MOCK_TOKEN"},
		{name: "unavailable", status: 503, body: "MOCK_PASSWORD MOCK_TOKEN"},
		{name: "bad JSON", status: 200, body: `{"token":MOCK_PASSWORD}`},
		{name: "empty token", status: 200, body: `{"token":""}`},
		{name: "whitespace token", status: 200, body: `{"token":" \t "}`},
		{name: "missing token", status: 200, body: `{}`},
		{name: "null token", status: 200, body: `{"token":null}`},
		{name: "wrong token type", status: 200, body: `{"token":42}`},
		{name: "trailing JSON", status: 200, body: `{"token":"MOCK_TOKEN"}{}`},
		{name: "oversized", status: 200, body: `{"token":"` + strings.Repeat("x", 16384) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logins, business atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/login" {
					logins.Add(1)
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)

					return
				}
				business.Add(1)
			}))
			defer server.Close()
			cmd := loginTestCommand(t, server, path, "MOCK_PASSWORD\n", "blocking", "status", "--password-stdin")
			err := cmd.Execute()
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "MOCK_PASSWORD")
			assert.NotContains(t, err.Error(), "MOCK_TOKEN")
			assert.EqualValues(t, 1, logins.Load())
			assert.Zero(t, business.Load())
		})
	}
}

func TestLoginPasswordInput(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		ok                bool
	}{
		{name: "spaces", input: " MOCK_PASSWORD \n", want: " MOCK_PASSWORD ", ok: true},
		{name: "CRLF", input: "MOCK_PASSWORD\r\n", want: "MOCK_PASSWORD", ok: true},
		{name: "EOF", input: "MOCK_PASSWORD", want: "MOCK_PASSWORD", ok: true},
		{name: "maximum", input: strings.Repeat("x", 1024) + "\n", want: strings.Repeat("x", 1024), ok: true},
		{name: "escaped", input: "\"\\\t\x00秘密\n", want: "\"\\\t\x00秘密", ok: true},
		{name: "empty"},
		{name: "empty line", input: "\n"},
		{name: "long", input: strings.Repeat("x", 1025)},
		{name: "multiple lines", input: "first\nsecond\n"},
		{name: "extra newline", input: "first\n\n"},
		{name: "invalid UTF8", input: string([]byte{0xff})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewRootCommand()
			cmd.SetIn(strings.NewReader(tc.input))
			password, err := readLoginPassword(cmd, true)
			defer clear(password)
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, tc.want, string(password))
			} else {
				require.Error(t, err)
				assert.Empty(t, password)
			}
		})
	}
}

func TestManagementTokenRejectedWithoutRetry(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	var logins, business atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/login" {
			logins.Add(1)
			_, _ = io.WriteString(w, `{"token":"MOCK_TOKEN"}`)

			return
		}
		if r.URL.Path == "/api/logout" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}
		business.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "MOCK_TOKEN")
	}))
	defer server.Close()
	cmd := loginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n", "stats", "--password-stdin")
	err := cmd.Execute()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "MOCK_TOKEN")
	assert.EqualValues(t, 1, logins.Load())
	assert.EqualValues(t, 1, business.Load())
}

func TestManagementLoginDoesNotFollowRedirects(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	var forwarded atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { forwarded.Add(1) }))
	defer target.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL, status)
			}))
			defer server.Close()
			cmd := loginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n", "blocking", "status", "--password-stdin")
			require.Error(t, cmd.Execute())
			assert.Zero(t, forwarded.Load())
		})
	}
}

func TestManagementLoginTLS(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	for _, tc := range []struct {
		name       string
		trusted    bool
		serverName string
		insecure   bool
		secureFlag bool
		wantCalls  int32
	}{
		{name: "trusted certificate", trusted: true, wantCalls: 2},
		{name: "trusted certificate with explicit secure flag", trusted: true, secureFlag: true, wantCalls: 2},
		{name: "untrusted certificate"},
		{name: "hostname mismatch", trusted: true, serverName: "wrong.example"},
		{name: "insecure with untrusted certificate", insecure: true, wantCalls: 2},
		{name: "insecure with hostname mismatch", trusted: true, serverName: "wrong.example", insecure: true, wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logins, business atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/login" {
					logins.Add(1)
					_, _ = io.WriteString(w, `{"token":"MOCK_TOKEN"}`)

					return
				}
				if r.URL.Path == "/api/logout" {
					w.WriteHeader(http.StatusNoContent)

					return
				}
				business.Add(1)
				_, _ = io.WriteString(w, `{"enabled":true}`)
			}))
			defer server.Close()
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			transport := &http.Transport{}
			if tc.trusted {
				transport = server.Client().Transport.(*http.Transport).Clone()
			}
			if tc.serverName != "" {
				transport.TLSClientConfig = transport.TLSClientConfig.Clone()
				transport.TLSClientConfig.ServerName = tc.serverName
			}
			http.DefaultTransport = transport
			args := []string{"blocking", "status", "--password-stdin"}
			if tc.secureFlag {
				args = append(args, "--insecure=false")
			}
			var cmd *cobra.Command
			if tc.insecure {
				cmd = loginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n", args...)
			} else {
				cmd = secureLoginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n", args...)
			}
			err := cmd.Execute()
			if tc.wantCalls == 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCalls/2, logins.Load())
			assert.Equal(t, tc.wantCalls/2, business.Load())
		})
	}
}

func TestManagementCommandsBypassProxy(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	var proxyRequests, apiRequests atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyRequests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/login" {
			_, _ = io.WriteString(w, `{"token":"MOCK_TOKEN"}`)

			return
		}
		if r.URL.Path == "/api/logout" {
			w.WriteHeader(http.StatusNoContent)

			return
		}
		_, _ = io.WriteString(w, `{"enabled":true}`)
	}))
	defer server.Close()
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	transport := server.Client().Transport.(*http.Transport).Clone()
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	transport.Proxy = http.ProxyURL(proxyURL)
	http.DefaultTransport = transport
	cmd := loginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n", "blocking", "status", "--password-stdin")
	require.NoError(t, cmd.Execute())
	assert.Zero(t, proxyRequests.Load())
	assert.EqualValues(t, 3, apiRequests.Load())
}

func TestPromptLoginPassword(t *testing.T) {
	var output bytes.Buffer
	reads := 0
	password, err := promptLoginPassword(&output, func() ([]byte, error) {
		reads++

		return []byte("MOCK_PASSWORD"), nil
	})
	defer clear(password)
	require.NoError(t, err)
	assert.Equal(t, 1, reads)
	assert.Equal(t, "Password: \n", output.String())
	assert.Equal(t, "MOCK_PASSWORD", string(password))
}

func TestLocalManagementHost(t *testing.T) {
	for _, tc := range []struct {
		name string
		host string
		ok   bool
	}{
		{name: "localhost", host: "localhost", ok: true},
		{name: "case insensitive localhost", host: "LOCALHOST", ok: true},
		{name: "IPv4 loopback", host: "127.42.0.9", ok: true},
		{name: "IPv6 loopback", host: "::1", ok: true},
		{name: "IPv4 wildcard", host: "0.0.0.0"},
		{name: "IPv6 wildcard", host: "::"},
		{name: "remote IPv4", host: "192.0.2.1"},
		{name: "remote hostname", host: "admin.example"},
		{name: "empty", host: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ensureLocalManagementHost(tc.host)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestLocalManagementDial(t *testing.T) {
	for _, tc := range []struct {
		name    string
		address string
		wantErr string
	}{
		{name: "remote IP", address: "192.0.2.1:4000", wantErr: "loopback"},
		{name: "remote hostname", address: "admin.example:4000", wantErr: "localhost"},
		{name: "bad address", address: "localhost", wantErr: "invalid local management address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connection, err := dialLocalManagement(t.Context(), "tcp", tc.address)
			if connection != nil {
				connection.Close()
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestRemoteManagementHostStopsBeforePromptOrRequest(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true}`)
	}))
	defer server.Close()

	for _, tc := range []struct {
		name   string
		config string
		host   string
	}{
		{name: "remote explicit host", config: loginTestConfig(t, true), host: "admin.example"},
		{name: "remote configured host", config: writeLoginConfig(t, "admin.example:4000", true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--config", tc.config}
			if tc.host != "" {
				args = append(args, "--apiHost", tc.host)
			}
			args = append(args, "blocking", "status")
			cmd := NewRootCommand()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetIn(strings.NewReader(""))
			cmd.SetContext(t.Context())
			cmd.SetArgs(args)
			err := cmd.Execute()
			require.ErrorContains(t, err, "loopback")
			assert.Zero(t, requests.Load())
		})
	}
}

func TestManagementHelpShowsPasswordStdin(t *testing.T) {
	root := NewRootCommand()
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetArgs([]string{"blocking", "status", "--help"})
	require.NoError(t, root.Execute())
	assert.Contains(t, output.String(), "--password-stdin")
}

func writeLoginConfig(t *testing.T, admin string, authenticated bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	data := "ports:\n  admin: '" + admin + "'\nlog: {level: error}\n"
	if authenticated {
		data += "auth:\n  username: MOCK_ADMIN\n  passwordHash: '$argon2id$v=19$m=65536,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'\n"
	}
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	return path
}

func loginTestCommand(t *testing.T, server *httptest.Server, path, input string, args ...string) *cobra.Command {
	t.Helper()

	return newLoginTestCommand(t, server, path, input, true, args...)
}

func secureLoginTestCommand(t *testing.T, server *httptest.Server, path, input string, args ...string) *cobra.Command {
	t.Helper()

	return newLoginTestCommand(t, server, path, input, false, args...)
}

func newLoginTestCommand(t *testing.T, server *httptest.Server, path, input string, insecure bool, args ...string) *cobra.Command {
	t.Helper()
	cmd := NewRootCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetIn(strings.NewReader(input))
	cmd.SetContext(t.Context())
	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	flags := []string{"--config", path, "--apiHost", endpoint.Hostname(), "--apiPort", endpoint.Port()}
	if insecure {
		flags = append(flags, "--insecure")
	}
	cmd.SetArgs(append(flags, args...))

	return cmd
}

func TestManagementLogin(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	t.Setenv("BROLLY_API_TOKEN", "MOCK_IGNORED_TOKEN")
	for _, command := range []struct {
		name     string
		args     []string
		requests int32
	}{
		{"blocking", []string{"blocking", "status"}, 1},
		{"stats", []string{"stats"}, 6},
	} {
		t.Run(command.name, func(t *testing.T) {
			var logins, business atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/login" {
					logins.Add(1)
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
					assert.Empty(t, r.Header.Get("Authorization"))
					var body map[string]string
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, map[string]string{"username": "MOCK_ADMIN", "password": " MOCK_PASSWORD "}, body)
					_, _ = io.WriteString(w, `{"token":"MOCK_LOGIN_TOKEN","expiresAt":"2026-12-18T00:00:00Z"}`)

					return
				}
				assert.Equal(t, "Bearer MOCK_LOGIN_TOKEN", r.Header.Get("Authorization"))
				if r.URL.Path == "/api/logout" {
					w.WriteHeader(http.StatusNoContent)

					return
				}
				business.Add(1)
				switch r.URL.Path {
				case "/api/blocking/status":
					_, _ = io.WriteString(w, `{"enabled":true}`)
				case "/api/stats/summary", "/api/stats/lists":
					_, _ = io.WriteString(w, `{}`)
				default:
					_, _ = io.WriteString(w, `[]`)
				}
			}))
			defer server.Close()
			path := loginTestConfig(t, true)
			cmd := loginTestCommand(t, server, path, " MOCK_PASSWORD \n", append(command.args, "--password-stdin")...)
			var output bytes.Buffer
			cmd.SetErr(&output)
			require.NoError(t, cmd.Execute())
			assert.EqualValues(t, 1, logins.Load())
			assert.Equal(t, command.requests, business.Load())
			assert.NotContains(t, output.String(), "MOCK_PASSWORD")
			assert.NotContains(t, output.String(), "MOCK_LOGIN_TOKEN")
		})
	}
}

func TestManagementLoginFailureStopsCommand(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	var logins, business atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/login" {
			logins.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, "MOCK_PASSWORD MOCK_TOKEN")

			return
		}
		business.Add(1)
	}))
	defer server.Close()
	cmd := loginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n", "blocking", "status", "--password-stdin")
	err := cmd.Execute()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "MOCK_PASSWORD")
	assert.NotContains(t, err.Error(), "MOCK_TOKEN")
	assert.EqualValues(t, 1, logins.Load())
	assert.Zero(t, business.Load())
}

func TestManagementLoginEscapesPassword(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	want := "quote: \" slash: \\ tab: \t zero: \x00 Unicode: 密码"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/login" {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}
		var request struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		assert.Equal(t, "MOCK_ADMIN", request.Username)
		assert.Equal(t, want, request.Password)
		_, _ = io.WriteString(w, `{"token":"MOCK_TOKEN"}`)
	}))
	defer server.Close()
	cmd := loginTestCommand(t, server, loginTestConfig(t, true), want+"\n", "blocking", "status", "--password-stdin", "--insecure")
	// A valid login response is enough here; the server can decline the business request.
	require.Error(t, cmd.Execute())
}

func TestManagementAnonymousIgnoresEnvironmentToken(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	t.Setenv("BROLLY_API_TOKEN", "MOCK_IGNORED_TOKEN")
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "/api/blocking/status", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true}`)
	}))
	defer server.Close()
	cmd := loginTestCommand(t, server, loginTestConfig(t, false), "", "blocking", "status")
	require.NoError(t, cmd.Execute())
	assert.EqualValues(t, 1, requests.Load())
}

func TestManagementNonterminalRequiresPasswordStdin(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { requests.Add(1) }))
	defer server.Close()
	cmd := loginTestCommand(t, server, loginTestConfig(t, true), "MOCK_PASSWORD\n", "blocking", "status")
	require.ErrorContains(t, cmd.Execute(), "--password-stdin")
	assert.Zero(t, requests.Load())
}
