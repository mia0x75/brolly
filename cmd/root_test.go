package cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	stdlog "log"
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

	"github.com/mia0x75/brolly/api"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	. "github.com/mia0x75/brolly/helpertest"
)

type managementRoundTrip func(*http.Request) (*http.Response, error)

func (fn managementRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestManagementCommandsInsecure(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	t.Setenv("BROLLY_API_TOKEN", "MOCK_TOKEN")
	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/blocking/status":
			_, _ = io.WriteString(w, `{"enabled":true}`)
		case "/api/query":
			_, _ = io.WriteString(w, `{"reason":"test","responseType":"RESOLVED","response":"","returnCode":"NOERROR"}`)
		case "/api/stats/summary", "/api/stats/lists":
			_, _ = io.WriteString(w, `{}`)
		default:
			_, _ = io.WriteString(w, `[]`)
		}
	}))
	server.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	configFile := filepath.Join(t.TempDir(), "missing.yml")
	for _, certificate := range []string{"untrusted", "hostname mismatch"} {
		t.Run(certificate, func(t *testing.T) {
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			host := endpoint.Hostname()
			if certificate == "hostname mismatch" {
				transport := server.Client().Transport.(*http.Transport).Clone()
				transport.TLSClientConfig.InsecureSkipVerify = false
				t.Cleanup(transport.CloseIdleConnections)
				http.DefaultTransport = transport
				host = "localhost"
			}
			for _, command := range []struct {
				name     string
				args     []string
				requests int32
			}{
				{name: "blocking", args: []string{"blocking", "status"}, requests: 1},
				{name: "query", args: []string{"query", "example.com"}, requests: 1},
				{name: "cache", args: []string{"cache", "flush"}, requests: 1},
				{name: "lists", args: []string{"lists", "refresh"}, requests: 1},
				{name: "stats", args: []string{"stats"}, requests: 6},
			} {
				t.Run(command.name, func(t *testing.T) {
					for _, test := range []struct {
						name     string
						flags    []string
						insecure bool
					}{
						{name: "secure default"},
						{name: "explicit insecure", flags: []string{"--insecure"}, insecure: true},
						{name: "explicit secure", flags: []string{"--insecure=false"}},
						{name: "secure after insecure"},
					} {
						t.Run(test.name, func(t *testing.T) {
							root := NewRootCommand()
							root.SetOut(io.Discard)
							root.SetErr(io.Discard)
							root.SetContext(t.Context())
							args := []string{"--config", configFile, "--apiHost", host, "--apiPort", endpoint.Port()}
							args = append(args, command.args...)
							root.SetArgs(append(args, test.flags...))
							before := requests.Load()
							err := root.Execute()
							if test.insecure {
								require.NoError(t, err)
								require.Equal(t, command.requests, requests.Load()-before)

								return
							}
							var certificateErr *tls.CertificateVerificationError
							require.ErrorAs(t, err, &certificateErr)
							switch certificate {
							case "hostname mismatch":
								var hostnameErr x509.HostnameError
								require.ErrorAs(t, err, &hostnameErr)
							default:
								var authorityErr x509.UnknownAuthorityError
								require.ErrorAs(t, err, &authorityErr)
							}
							require.Equal(t, before, requests.Load())
						})
					}
				})
			}
		})
	}
	t.Run("command flags stay independent", func(t *testing.T) {
		insecure := NewRootCommand()
		require.NoError(t, insecure.PersistentFlags().Set("insecure", "true"))
		secure := NewRootCommand()
		apiHost = endpoint.Hostname()
		port, err := strconv.ParseUint(endpoint.Port(), 10, 16)
		require.NoError(t, err)
		apiPort = uint16(port)
		client, err := newAPIClient(insecure)
		require.NoError(t, err)
		_, err = client.BlockingStatusWithResponse(t.Context())
		require.NoError(t, err)
		client, err = newAPIClient(secure)
		require.NoError(t, err)
		_, err = client.BlockingStatusWithResponse(t.Context())
		var certificateErr *tls.CertificateVerificationError
		require.ErrorAs(t, err, &certificateErr)
	})
}

func TestManagementRequestsHaveOverallTimeout(t *testing.T) {
	for _, name := range []string{"generated client", "stats client"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				original := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = original })
				http.DefaultTransport = managementRoundTrip(func(request *http.Request) (*http.Response, error) {
					<-request.Context().Done()

					return nil, request.Context().Err()
				})
				// A generous caller deadline also bounds the pre-fix failure.
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				start := time.Now()
				err := runManagementRequest(ctx, name)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Less(t, time.Since(start), 30*time.Second, "the CLI must set its own overall request timeout")
			})
		})
	}
}

func TestManagementRequestsHonorCallerCancellation(t *testing.T) {
	for _, name := range []string{"generated client", "stats client"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				original := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = original })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				http.DefaultTransport = managementRoundTrip(func(request *http.Request) (*http.Response, error) {
					cancel()
					<-request.Context().Done()

					return nil, request.Context().Err()
				})
				start := time.Now()
				require.ErrorIs(t, runManagementRequest(ctx, name), context.Canceled)
				require.Zero(t, time.Since(start))
			})
		})
	}
}

func TestManagementRequestsHonorCallerDeadline(t *testing.T) {
	for _, name := range []string{"generated client", "stats client"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				original := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = original })
				http.DefaultTransport = managementRoundTrip(func(request *http.Request) (*http.Response, error) {
					<-request.Context().Done()

					return nil, request.Context().Err()
				})
				ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
				defer cancel()
				start := time.Now()
				require.ErrorIs(t, runManagementRequest(ctx, name), context.DeadlineExceeded)
				require.Equal(t, time.Millisecond, time.Since(start))
			})
		})
	}
}

func TestManagementCommandsKeepResultsAtQuietLogLevels(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/blocking/status" {
			_, _ = io.WriteString(w, `{"enabled":true}`)

			return
		}
		_, _ = io.WriteString(w, `{"reason":"synthetic","responseType":"RESOLVED","response":"192.0.2.1","returnCode":"NOERROR","upstream":"dns.example","matches":[{"listType":"allowlist","group":"ads","rule":"example.test","ruleType":"exact","source":"inline"}]}`)
	}))
	server.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	t.Cleanup(server.Close)
	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	originalTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	for _, level := range []string{"trace", "debug", "info", "warn", "error", "fatal", "panic"} {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{name: "blocking status", args: []string{"blocking", "status"}, want: "blocking enabled"},
			{name: "query", args: []string{"query", "example.test"}, want: "dns.example"},
			{name: "verbose query", args: []string{"query", "-v", "example.test"}, want: "inline"},
		} {
			t.Run(level+"/"+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yml")
				data := "ports: {admin: '" + endpoint.Host + "'}\nlog: {level: " + level + ", timestamp: false}\n"
				require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
				hook, cleanup := log.Capture(log.Log())
				t.Cleanup(cleanup)

				root := NewRootCommand()
				root.SetOut(io.Discard)
				root.SetErr(io.Discard)
				root.SetContext(t.Context())
				root.SetArgs(append([]string{"--config", path, "--insecure"}, tc.args...))
				require.NoError(t, root.Execute())
				require.Contains(t, strings.Join(hook.Messages(), "\n"), tc.want)
				log.Log().Debug("command debug details")
				if level == "trace" || level == "debug" {
					require.Contains(t, hook.Messages(), "command debug details")
				} else {
					require.NotContains(t, hook.Messages(), "command debug details")
				}
			})
		}
	}
}

func runManagementRequest(ctx context.Context, name string) error {
	client, err := newAPIClient(&cobra.Command{})
	if err != nil {
		return err
	}
	switch name {
	case "generated client":
		_, err = client.BlockingStatusWithResponse(ctx)

		return err
	case "stats client":
		var summary statsSummary

		return client.getJSON(ctx, "/api/stats/summary", nil, &summary)
	default:
		return errors.New("unknown management request path")
	}
}

func TestCommandsKeepExplicitDefaultConfigPath(t *testing.T) {
	saveCommandGlobals(t)
	t.Cleanup(log.SaveSettings(log.Log()))
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(defaultConfigPath,
		[]byte("upstreams: {groups: {default: [192.0.2.53]}}\nports: {admin: '127.0.0.1:4000'}\n"), 0o600))
	t.Setenv(configFileEnvVar, "missing-environment-config.yml")
	for _, name := range []string{"root", "serve", "refresh", "healthcheck"} {
		t.Run(name, func(t *testing.T) {
			root := NewRootCommand()
			args := []string{"--config", defaultConfigPath}
			command := root
			if name != "root" {
				var err error
				command, _, err = root.Find([]string{name})
				require.NoError(t, err)
				args = append([]string{name}, args...)
			}
			called := false
			command.RunE = func(_ *cobra.Command, _ []string) error {
				called = true
				cfg, err := loadConfig(true, func(*config.Config) {})
				if err == nil {
					require.Equal(t, config.ListenConfig{"127.0.0.1:4000"}, cfg.Ports.Admin)
				}

				return err
			}
			root.SetArgs(args)
			require.NoError(t, root.Execute())
			require.True(t, called)
		})
	}
}

func TestVersionDoesNotRequireConfiguration(t *testing.T) {
	saveCommandGlobals(t)
	t.Setenv(configFileEnvVar, "")
	command := NewRootCommand()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"version"})
	require.NoError(t, command.Execute())
}

// Mock implementation of codeWithStatus interface for testing
type mockResponse struct {
	statusCode int
	status     string
}

func (m mockResponse) StatusCode() int {
	return m.statusCode
}

func (m mockResponse) Status() string {
	return m.status
}

var _ = Describe("root command", func() {
	When("Version command is called", func() {
		It("should execute without error", func() {
			c := NewRootCommand()
			c.SetOut(io.Discard)
			c.SetArgs([]string{"help"})
			err := c.Execute()
			Expect(err).Should(Succeed())
		})
	})

	When("Config provided", func() {
		var (
			tmpDir        *TmpFolder
			tmpFile       *TmpFile
			dohOnlyConfig *TmpFile
		)

		BeforeEach(func() {
			configPath = defaultConfigPath

			tmpDir = NewTmpFolder("RootCommand")
			tmpFile = tmpDir.CreateStringFile("config",
				"upstreams:",
				"  groups:",
				"    default:",
				"      - 1.1.1.1",
				"blocking:",
				"  denylists:",
				"    ads:",
				"      - https://s3.amazonaws.com/lists.disconnect.me/simple_ad.txt",
				"  clientGroupsBlock:",
				"    default:",
				"      - ads",
				"ports:",
				"  dns: 5333",
			)
			dohOnlyConfig = tmpDir.CreateStringFile("config_without_admin",
				"upstreams:", "  groups:", "    default:", "      - 1.1.1.1",
				"ports:", "  http: 4000",
			)
		})

		It("rejects API commands when ports.admin is not configured", func() {
			command := NewRootCommand()
			command.SetArgs([]string{"refresh", "--config", dohOnlyConfig.Path})

			Expect(command.Execute()).Should(MatchError("ports.admin is not configured"))
		})

		It("allows an explicit API address without ports.admin", func() {
			command := NewRootCommand()
			server := testHTTPAPIServer(func(http.ResponseWriter, *http.Request) {})
			DeferCleanup(server.Close)
			command.SetArgs([]string{
				"refresh", "--config", dohOnlyConfig.Path,
				"--apiHost", apiHost, "--apiPort", strconv.Itoa(int(apiPort)),
			})

			Expect(command.Execute()).Should(Succeed())
		})

		It("should accept old env var", func() {
			os.Setenv(configFileEnvVarOld, tmpFile.Path)
			DeferCleanup(func() { os.Unsetenv(configFileEnvVarOld) })

			_, err := initConfig()
			Expect(err).Should(Succeed())

			Expect(configPath).Should(Equal(tmpFile.Path))
		})

		It("should accept new env var", func() {
			os.Setenv(configFileEnvVar, tmpFile.Path)
			DeferCleanup(func() { os.Unsetenv(configFileEnvVar) })

			_, err := initConfig()
			Expect(err).Should(Succeed())

			Expect(configPath).Should(Equal(tmpFile.Path))
		})

		It("should keep command output in the terminal when the server logs to syslog", func() {
			syslogConfig := tmpDir.CreateStringFile("config_with_syslog",
				"upstreams:",
				"  groups:",
				"    default:",
				"      - 1.1.1.1",
				"log:",
				"  target: syslog",
				"  syslog:",
				"    network: udp",
				"    address: 127.0.0.1:1",
			)

			configPath = syslogConfig.Path

			_, err := initConfig()
			Expect(err).Should(Succeed())
			logCfg := commandLogConfig(&config.Config{Log: log.Config{Target: log.TargetTypeSyslog}})
			Expect(logCfg.Target).Should(Equal(log.TargetTypeStdout))
		})

		It("should handle config with management port", func() {
			configWithAdmin := tmpDir.CreateStringFile("config_with_admin",
				"upstreams:",
				"  groups:",
				"    default:",
				"      - 1.1.1.1",
				"ports:",
				"  admin:",
				"    - 127.0.0.1:8080",
			)

			configPath = configWithAdmin.Path

			_, err := initConfig()
			Expect(err).Should(Succeed())
			Expect(apiHost).Should(Equal("127.0.0.1"))
			Expect(apiPort).Should(Equal(uint16(8080)))
		})

		DescribeTable("explicit management flags override configuration", func(flags []string, expectedURL string) {
			configWithAdmin := tmpDir.CreateStringFile("config_with_admin",
				"upstreams:", "  groups:", "    default:", "      - 1.1.1.1",
				"ports:", "  admin: 127.0.0.1:8080",
			)
			command := NewRootCommand()
			Expect(command.ParseFlags(append([]string{"--config", configWithAdmin.Path}, flags...))).Should(Succeed())
			Expect(initConfigPreRun(command, nil)).Should(Succeed())
			Expect(apiURL()).Should(Equal(expectedURL))
		},
			Entry("defaults use config", []string{}, "https://127.0.0.1:8080/api"),
			Entry("certificate hostname", []string{"--apiHost", "admin.example"}, "https://admin.example:8080/api"),
			Entry("explicit default hostname", []string{"--apiHost", "localhost"}, "https://localhost:8080/api"),
			Entry("explicit port", []string{"--apiPort", "8443"}, "https://127.0.0.1:8443/api"),
			Entry("both flags", []string{"--apiHost", "admin.example", "--apiPort", "8443"}, "https://admin.example:8443/api"),
		)

		It("should handle config with invalid management port", func() {
			configWithInvalidAdmin := tmpDir.CreateStringFile("config_with_invalid_admin",
				"upstreams:",
				"  groups:",
				"    default:",
				"      - 1.1.1.1",
				"ports:",
				"  admin:",
				"    - 127.0.0.1:invalid",
			)

			configPath = configWithInvalidAdmin.Path

			_, err := initConfig()
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("invalid ports.admin"))
		})
	})

	Describe("apiURL function", func() {
		It("should return correct URL with default values", func() {
			apiHost = defaultHost
			apiPort = defaultPort

			url := apiURL()
			Expect(url).Should(Equal("https://localhost:4000/api"))
		})

		It("should return correct URL with custom values", func() {
			apiHost = "127.0.0.1"
			apiPort = 8080

			url := apiURL()
			Expect(url).Should(Equal("https://127.0.0.1:8080/api"))
		})
	})

	DescribeTable("HTTPS management clients share Bearer authorization", func(token, expected string) {
		GinkgoT().Setenv("BROLLY_API_TOKEN", "MOCK_IGNORED_TOKEN")
		ctx := context.WithValue(GinkgoT().Context(), managementSessionKey{}, &managementSession{token: token})
		requests := make(chan *http.Request, 2)
		ts := testHTTPAPIServer(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			requests <- r
			writeTestJSON(w, api.ApiBlockingStatus{Enabled: true})
		})
		DeferCleanup(ts.Close)
		client, err := newAPIClient(&cobra.Command{})
		Expect(err).Should(Succeed())
		response, err := client.BlockingStatusWithResponse(ctx)
		Expect(err).Should(Succeed())
		Expect(response.StatusCode()).Should(Equal(http.StatusOK))
		var summary statsSummary
		Expect(client.getJSON(ctx, "/api/stats/summary", nil, &summary)).Should(Succeed())
		for range 2 {
			request := <-requests
			Expect(request.TLS).ShouldNot(BeNil())
			Expect(request.Header.Get("Authorization")).Should(Equal(expected))
		}
	}, Entry("with a token", "test-only-token", "Bearer test-only-token"), Entry("without a token", "", ""))

	It("does not skip management certificate verification", func() {
		ts := testHTTPAPIServer(func(_ http.ResponseWriter, _ *http.Request) {
			defer GinkgoRecover()
			Fail("an untrusted TLS connection must not reach the API")
		})
		DeferCleanup(ts.Close)
		transport := &http.Transport{}
		DeferCleanup(transport.CloseIdleConnections)
		http.DefaultTransport = transport
		client, err := newAPIClient(&cobra.Command{})
		Expect(err).Should(Succeed())
		_, err = client.BlockingStatusWithResponse(GinkgoT().Context())
		Expect(err).Should(MatchError(ContainSubstring("certificate signed by unknown authority")))
		var summary statsSummary
		Expect(client.getJSON(GinkgoT().Context(), "/api/stats/summary", nil, &summary)).Should(
			MatchError(ContainSubstring("certificate signed by unknown authority")),
		)
	})

	Describe("printOkOrError function", func() {
		It("should return nil for OK status", func() {
			resp := mockResponse{
				statusCode: http.StatusOK,
				status:     "200 OK",
			}

			err := printOkOrError(resp)
			Expect(err).ShouldNot(HaveOccurred())
		})

		It("should return error for non-OK status", func() {
			resp := mockResponse{
				statusCode: http.StatusBadRequest,
				status:     "400 Bad Request",
			}

			err := printOkOrError(resp)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("400 Bad Request"))
			Expect(err.Error()).Should(Equal("response NOK, 400 Bad Request"))
		})
	})

	Describe("Command execution", func() {
		BeforeEach(func() {
			// Reset to default values before each test
			configPath = defaultConfigPath
			apiHost = defaultHost
			apiPort = defaultPort
		})

		It("should create root command with all subcommands", func() {
			cmd := NewRootCommand()

			// Check if all subcommands are added
			subCmdNames := make([]string, 0, len(cmd.Commands()))
			for _, subCmd := range cmd.Commands() {
				subCmdNames = append(subCmdNames, subCmd.Name())
			}

			expectedCmds := []string{
				"refresh", "query", "version", "serve",
				"blocking", "lists", "healthcheck", "cache", "validate", "auth",
			}
			for _, expected := range expectedCmds {
				Expect(subCmdNames).Should(ContainElement(expected))
			}
		})

		It("should set flags correctly", func() {
			cmd := NewRootCommand()

			// Test config flag
			configFlag := cmd.PersistentFlags().Lookup("config")
			Expect(configFlag).ShouldNot(BeNil())
			Expect(configFlag.Shorthand).Should(Equal("c"))
			Expect(configFlag.DefValue).Should(Equal(defaultConfigPath))

			// Test apiHost flag
			apiHostFlag := cmd.PersistentFlags().Lookup("apiHost")
			Expect(apiHostFlag).ShouldNot(BeNil())
			Expect(apiHostFlag.DefValue).Should(Equal(defaultHost))

			// Test apiPort flag
			apiPortFlag := cmd.PersistentFlags().Lookup("apiPort")
			Expect(apiPortFlag).ShouldNot(BeNil())
			Expect(apiPortFlag.DefValue).Should(Equal("4000"))
		})
	})
})
