package lists

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/evt"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
)

func TestDownloadRejectsOversizedResponseWithoutRetry(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Length", "67108865")
		_, _ = io.WriteString(w, "partial.example\n")
	}))
	defer server.Close()
	dl := newDownloader(config.Downloader{Attempts: 2}, nil)
	reader, err := dl.DownloadFile(t.Context(), server.URL)
	if reader != nil {
		_ = reader.Close()
	}
	require.ErrorContains(t, err, "exceeds")
	require.Nil(t, reader)
	require.EqualValues(t, 1, requests.Load())
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestDownloaderRejectsHTTPSDowngrade(t *testing.T) {
	var plainRequests atomic.Int32
	var secureURL string
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upgrade" {
			http.Redirect(w, r, secureURL+"/downgrade", http.StatusFound)

			return
		}
		plainRequests.Add(1)
		_, _ = io.WriteString(w, "changed.example\n")
	}))
	defer plain.Close()

	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL, http.StatusFound)
	}))
	defer secure.Close()
	secureURL = secure.URL

	dl := newDownloader(config.Downloader{Attempts: 1}, secure.Client().Transport)
	for _, link := range []string{secure.URL, plain.URL + "/upgrade"} {
		reader, err := dl.DownloadFile(t.Context(), link)
		if reader != nil {
			_ = reader.Close()
		}
		require.ErrorContains(t, err, "redirect from HTTPS to HTTP is not allowed")
		require.Nil(t, reader)
	}
	require.Zero(t, plainRequests.Load())
}

func TestDownloaderAllowsSafeRedirects(t *testing.T) {
	for _, tls := range []bool{false, true} {
		name := "http"
		if tls {
			name = "https"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirect" {
					http.Redirect(w, r, "/list", http.StatusFound)

					return
				}
				_, _ = io.WriteString(w, "accepted.example\n")
			}))
			if tls {
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			dl := newDownloader(config.Downloader{Attempts: 1}, server.Client().Transport)
			reader, err := dl.DownloadFile(t.Context(), server.URL+"/redirect")
			require.NoError(t, err)
			defer reader.Close()
			body, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Equal(t, "accepted.example\n", string(body))
		})
	}
}

type countedDownloadBody struct {
	remaining int64
	read      int64
	closed    bool
}

func (b *countedDownloadBody) Read(p []byte) (int, error) {
	n := int(min(int64(len(p)), b.remaining))
	if n == 0 {
		return 0, io.EOF
	}
	clear(p[:n])
	b.remaining -= int64(n)
	b.read += int64(n)

	return n, nil
}

func (b *countedDownloadBody) Close() error {
	b.closed = true

	return nil
}

func TestStageDownloadBoundsActualBodySize(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	for _, tc := range []struct {
		name string
		size int64
		fail bool
	}{
		{name: "empty"},
		{name: "at limit", size: 64 << 20},
		{name: "over limit", size: 64<<20 + 1, fail: true},
		{name: "does not drain oversized source", size: 128 << 20, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countedDownloadBody{remaining: tc.size}
			reader, err := stageDownload(body)
			if reader != nil {
				defer reader.Close()
			}
			require.True(t, body.closed)
			if tc.fail {
				require.ErrorContains(t, err, "exceeds")
				require.Nil(t, reader)
				require.EqualValues(t, 64<<20+1, body.read)
			} else {
				require.NoError(t, err)
				n, readErr := io.Copy(io.Discard, reader)
				require.NoError(t, readErr)
				require.Equal(t, tc.size, n)
				require.NoError(t, reader.Close())
			}
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

var _ = Describe("Downloader", func() {
	var (
		sutConfig                     config.Downloader
		sut                           *httpDownloader
		failedDownloadCountEvtChannel chan string
		loggerHook                    *log.Recorder
	)
	BeforeEach(func() {
		var err error

		sutConfig, err = config.WithDefaults[config.Downloader]()
		Expect(err).Should(Succeed())

		failedDownloadCountEvtChannel = make(chan string, 5)
		// collect received events in the channel
		fn := func(url string) {
			failedDownloadCountEvtChannel <- url
		}
		Expect(Bus().Subscribe(CachingFailedDownloadChanged, fn)).Should(Succeed())
		DeferCleanup(func() {
			Expect(Bus().Unsubscribe(CachingFailedDownloadChanged, fn)).Should(Succeed())
		})

		var cleanup func()
		loggerHook, cleanup = log.Capture(log.Log())
		DeferCleanup(cleanup)
		DeferCleanup(loggerHook.Reset)
	})

	JustBeforeEach(func() {
		sut = newDownloader(sutConfig, nil)
	})

	Describe("NewDownloader", func() {
		It("Should use provided parameters", func() {
			transport := new(http.Transport)

			sut = NewDownloader(
				config.Downloader{
					Attempts: 5,
					Cooldown: config.Duration(2 * time.Second),
					Timeout:  config.Duration(5 * time.Second),
				},
				transport,
			).(*httpDownloader)

			Expect(sut.cfg.Attempts).Should(BeNumerically("==", 5))
			Expect(sut.cfg.Timeout).Should(BeNumerically("==", 5*time.Second))
			Expect(sut.cfg.Cooldown).Should(BeNumerically("==", 2*time.Second))
			Expect(sut.client.Transport).Should(BeIdenticalTo(transport))
		})
	})

	When("attempts is zero", func() {
		BeforeEach(func() {
			sutConfig.Attempts = 0
			sutConfig.Cooldown = config.Duration(time.Millisecond)
		})

		It("uses the default retry limit", func(ctx context.Context) {
			downloadCtx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)

			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if hits.Add(1) > 3 {
					cancel()
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			DeferCleanup(server.Close)

			reader, err := sut.DownloadFile(downloadCtx, server.URL)

			Expect(hits.Load()).Should(BeNumerically("==", 3))
			Expect(err).Should(MatchError(ContainSubstring("got status code 404")))
			Expect(reader).Should(BeNil())
			Expect(failedDownloadCountEvtChannel).Should(HaveLen(3))
		})
	})

	Describe("Download of a file", func() {
		var server *httptest.Server
		DescribeTable("enforces download phase deadlines", func(ctx context.Context, headerTimeout, bodyTimeout time.Duration, flush, customTransport bool) {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if flush {
					w.WriteHeader(http.StatusOK)
					_ = http.NewResponseController(w).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(300 * time.Millisecond):
					_, _ = w.Write([]byte("example.com"))
				}
			}))
			DeferCleanup(server.Close)
			sutConfig.Attempts = 1
			sutConfig.Timeout = config.Duration(time.Second)
			sutConfig.ReadHeaderTimeout = config.Duration(headerTimeout)
			sutConfig.ReadTimeout = config.Duration(bodyTimeout)
			var transport http.RoundTripper
			if customTransport {
				transport = struct{ http.RoundTripper }{http.DefaultTransport}
			}
			sut = newDownloader(sutConfig, transport)
			reader, err := sut.DownloadFile(ctx, server.URL)
			if err == nil {
				DeferCleanup(reader.Close)
				_, err = io.ReadAll(reader)
			}
			Expect(err).Should(HaveOccurred())
			var netErr net.Error
			Expect(errors.As(err, &netErr)).Should(BeTrue())
			Expect(netErr.Timeout()).Should(BeTrue())
		},
			Entry("response headers", 30*time.Millisecond, time.Second, false, false),
			Entry("response body", time.Second, 30*time.Millisecond, true, false),
			Entry("response headers with a custom transport", 30*time.Millisecond, time.Second, false, true),
		)

		DescribeTable("disables phase deadlines for nonpositive values", func(ctx context.Context, timeout config.Duration) {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(40 * time.Millisecond)
				w.WriteHeader(http.StatusOK)
				_ = http.NewResponseController(w).Flush()
				time.Sleep(40 * time.Millisecond)
				_, _ = w.Write([]byte("example.com"))
			}))
			DeferCleanup(server.Close)
			sutConfig.ReadHeaderTimeout = timeout
			sutConfig.ReadTimeout = timeout
			sut = newDownloader(sutConfig, nil)
			reader, err := sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(Succeed())
			DeferCleanup(reader.Close)
			content, err := io.ReadAll(reader)
			Expect(err).Should(Succeed())
			Expect(string(content)).Should(Equal("example.com"))
		},
			Entry("zero", config.Duration(0)),
			Entry("negative", config.Duration(-1)),
		)

		It("redacts URLs in errors and retry logs while sending credentials", func(ctx context.Context) {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, password, ok := r.BasicAuth()
				Expect(ok).Should(BeTrue())
				Expect(user).Should(Equal("MOCK_USER"))
				Expect(password).Should(Equal("MOCK_PASSWORD"))
				Expect(r.URL.Query().Get("token")).Should(Equal("MOCK_TOKEN"))
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			DeferCleanup(server.Close)
			sut.cfg.Attempts = 1
			link := strings.Replace(server.URL, "http://", "http://MOCK_USER:MOCK_PASSWORD@", 1) + "?token=MOCK_TOKEN"
			opener, err := NewSourceOpener("", config.NewBytesSources(link)[0], sut)
			Expect(err).Should(Succeed())
			_, err = opener.Open(ctx)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).ShouldNot(ContainSubstring("MOCK_"))
			for _, record := range loggerHook.Records() {
				Expect(record.Message).ShouldNot(ContainSubstring("MOCK_"))
				Expect(log.RecordFields(record)["link"]).ShouldNot(ContainSubstring("MOCK_"))
			}
		})

		DescribeTable("redacts request errors", func(ctx context.Context, link string) {
			sut.cfg.Attempts = 1
			_, err := sut.DownloadFile(ctx, link)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).ShouldNot(ContainSubstring("MOCK_"))
			Expect(loggerHook.LastRecord().Message).ShouldNot(ContainSubstring("MOCK_"))
			Expect(log.RecordFields(loggerHook.LastRecord())["link"]).ShouldNot(ContainSubstring("MOCK_"))
			Expect(failedDownloadCountEvtChannel).Should(Receive(Not(ContainSubstring("MOCK_"))))
		},
			Entry("malformed URL", "http://MOCK_USER:MOCK_PASSWORD@example.com/%zz?token=MOCK_TOKEN"),
			Entry("unsupported protocol", "wrong://MOCK_USER:MOCK_PASSWORD@example.com/?token=MOCK_TOKEN"),
			Entry("opaque URL", "https:MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN"),
			Entry("single slash", "https:/MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN"),
			Entry("missing colon", "https//MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN"),
			Entry("extra slash", "https///MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN"),
			Entry("opaque unsupported protocol", "httpx:MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN"),
		)

		DescribeTable("redacts a failed redirect target", func(ctx context.Context, target string) {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", target)
				w.WriteHeader(http.StatusFound)
			}))
			DeferCleanup(server.Close)
			sut.cfg.Attempts = 1
			_, err := sut.DownloadFile(ctx, server.URL)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).ShouldNot(ContainSubstring("MOCK_"))
			Expect(loggerHook.LastRecord().Message).ShouldNot(ContainSubstring("MOCK_"))
		},
			Entry("absolute", "https://MOCK_USER:MOCK_PASSWORD@example.com/%zz?token=MOCK_TOKEN"),
			Entry("relative", "/%zz?token=MOCK_TOKEN"),
		)

		It("redacts URLs when falling back to a cached source", func(ctx context.Context) {
			server = httptest.NewServer(http.NotFoundHandler())
			link := server.URL + "?token=MOCK_TOKEN"
			server.Close()
			sut.cfg.Attempts = 1
			cached := newCachingDownloader(sut, GinkgoT().TempDir())
			Expect(os.WriteFile(cacheFilePath(cached.dir, link), []byte("example.com"), 0o600)).Should(Succeed())
			reader, err := cached.DownloadFile(ctx, link)
			Expect(err).Should(Succeed())
			DeferCleanup(reader.Close)
			content, err := io.ReadAll(reader)
			Expect(err).Should(Succeed())
			Expect(string(content)).Should(Equal("example.com"))
			for _, record := range loggerHook.Records() {
				Expect(record.Message).ShouldNot(ContainSubstring("MOCK_"))
				for _, value := range log.RecordFields(record) {
					Expect(fmt.Sprint(value)).ShouldNot(ContainSubstring("MOCK_"))
				}
			}
		})

		It("cancels immediately during a retry cooldown", func(ctx context.Context) {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			DeferCleanup(server.Close)
			child, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			sut.cfg.Attempts = 3
			sut.cfg.Cooldown = config.Duration(time.Hour)
			result := make(chan error, 1)
			go func() {
				_, err := sut.DownloadFile(child, server.URL)
				result <- err
			}()
			Eventually(failedDownloadCountEvtChannel).Should(Receive(Equal(server.URL)))
			cancel()
			var err error
			Eventually(result, "200ms").Should(Receive(&err))
			Expect(errors.Is(err, context.Canceled)).Should(BeTrue())
		})

		It("closes an error response without draining an unbounded body", func(ctx context.Context) {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done()
			}))
			DeferCleanup(server.Close)
			child, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			sut.cfg.Attempts = 1
			result := make(chan error, 1)
			go func() {
				_, err := sut.DownloadFile(child, server.URL)
				result <- err
			}()
			var err error
			Eventually(result, "500ms").Should(Receive(&err))
			Expect(err).Should(MatchError(ContainSubstring("status code 503")))
		})

		When("Download was successful", func() {
			BeforeEach(func() {
				server = TestServer("line.one\nline.two")
				sut = newDownloader(sutConfig, nil)
			})
			It("Should return all lines from the file", func(ctx context.Context) {
				reader, err := sut.DownloadFile(ctx, server.URL)

				Expect(err).Should(Succeed())
				Expect(reader).ShouldNot(BeNil())
				DeferCleanup(reader.Close)
				buf := new(strings.Builder)
				_, err = io.Copy(buf, reader)
				Expect(err).Should(Succeed())
				Expect(buf.String()).Should(Equal("line.one\nline.two"))
			})
		})
		When("Server returns NOT_FOUND (404)", func() {
			BeforeEach(func() {
				server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
					rw.WriteHeader(http.StatusNotFound)
				}))
				DeferCleanup(server.Close)

				sutConfig.Attempts = 3
			})
			It("Should return error", func(ctx context.Context) {
				reader, err := sut.DownloadFile(ctx, server.URL)

				Expect(err).Should(HaveOccurred())
				Expect(reader).Should(BeNil())
				Expect(err.Error()).Should(ContainSubstring("got status code 404"))
				Expect(failedDownloadCountEvtChannel).Should(HaveLen(3))
				Expect(failedDownloadCountEvtChannel).Should(Receive(Equal(server.URL)))
			})
		})
		When("Wrong URL is defined", func() {
			BeforeEach(func() {
				sutConfig.Attempts = 1
			})
			It("Should return error", func(ctx context.Context) {
				_, err := sut.DownloadFile(ctx, "somewrongurl")

				Expect(err).Should(HaveOccurred())
				Expect(loggerHook.LastRecord().Message).Should(ContainSubstring("Can't download file: "))
				// failed download event was emitted only once
				Expect(failedDownloadCountEvtChannel).Should(HaveLen(1))
				Expect(failedDownloadCountEvtChannel).Should(Receive(Equal("[redacted URL]")))
			})
		})

		When("If timeout occurs on first request", func() {
			var attempt uint64 = 1

			BeforeEach(func() {
				sutConfig = config.Downloader{
					Timeout:  config.Duration(20 * time.Millisecond),
					Attempts: 3,
					Cooldown: config.Duration(time.Millisecond),
				}

				// should produce a timeout on first attempt
				server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
					a := atomic.LoadUint64(&attempt)
					atomic.AddUint64(&attempt, 1)
					if a == 1 {
						time.Sleep(500 * time.Millisecond)
					} else {
						_, err := rw.Write([]byte("blocked1.com"))
						Expect(err).Should(Succeed())
					}
				}))
			})
			It("Should perform a retry and return file content", func(ctx context.Context) {
				reader, err := sut.DownloadFile(ctx, server.URL)
				Expect(err).Should(Succeed())
				Expect(reader).ShouldNot(BeNil())
				DeferCleanup(reader.Close)

				buf := new(strings.Builder)
				_, err = io.Copy(buf, reader)
				Expect(err).Should(Succeed())
				Expect(buf.String()).Should(Equal("blocked1.com"))

				// failed download event was emitted only once
				Expect(failedDownloadCountEvtChannel).Should(HaveLen(1))
				Expect(failedDownloadCountEvtChannel).Should(Receive(Equal(server.URL)))
				Expect(loggerHook.LastRecord().Message).Should(ContainSubstring("Temporary network err / Timeout occurred: "))
			})
		})
		When("If timeout occurs on all request", func() {
			BeforeEach(func() {
				sutConfig = config.Downloader{
					Timeout:  config.Duration(10 * time.Millisecond),
					Attempts: 3,
					Cooldown: config.Duration(time.Millisecond),
				}

				// should always produce a timeout
				server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
					time.Sleep(20 * time.Millisecond)
				}))
			})
			It("Should perform a retry until max retry attempt count is reached and return TransientError",
				func(ctx context.Context) {
					reader, err := sut.DownloadFile(ctx, server.URL)
					Expect(err).Should(HaveOccurred())
					Expect(errors.As(err, new(*TransientError))).Should(BeTrue())
					Expect(err.Error()).Should(ContainSubstring("Timeout"))
					Expect(reader).Should(BeNil())

					// failed download event was emitted 3 times
					Expect(failedDownloadCountEvtChannel).Should(HaveLen(3))
					Expect(failedDownloadCountEvtChannel).Should(Receive(Equal(server.URL)))
				})
		})
		When("DNS resolution of passed URL fails", func() {
			BeforeEach(func() {
				sutConfig = config.Downloader{
					Timeout:  config.Duration(2 * time.Second),
					Attempts: 3,
					Cooldown: 200 * config.Duration(time.Millisecond),
				}
			})
			It("Should perform a retry until max retry attempt count is reached and return DNS-related error",
				func(ctx context.Context) {
					sut.client.Transport = &http.Transport{
						DialContext: func(context.Context, string, string) (net.Conn, error) {
							return nil, &net.DNSError{Err: "no such host", Name: "xyz.example.com"}
						},
					}

					reader, err := sut.DownloadFile(ctx, "http://xyz.example.com")
					Expect(err).Should(HaveOccurred())

					// Check if it's a DNS error or contains DNS-related message
					var dnsError *net.DNSError
					isDNSError := errors.As(err, &dnsError)
					containsDNSErrorMessage := strings.Contains(strings.ToLower(err.Error()), "lookup") ||
						strings.Contains(strings.ToLower(err.Error()), "dns") ||
						strings.Contains(strings.ToLower(err.Error()), "resolve") ||
						strings.Contains(strings.ToLower(err.Error()), "unknown host")

					Expect(isDNSError || containsDNSErrorMessage).Should(BeTrue(),
						"expected DNS-related error, got: %v", err)
					Expect(reader).Should(BeNil())

					// failed download event was emitted 3 times
					Expect(failedDownloadCountEvtChannel).Should(HaveLen(3))
					Expect(failedDownloadCountEvtChannel).Should(Receive(Equal("http://xyz.example.com")))

					// Use Or() to combine matchers instead of the | operator
					Expect(loggerHook.LastRecord().Message).Should(Or(
						ContainSubstring("Can't download file:"),
						ContainSubstring("Name resolution err:"),
					))
				})
		})
		When("a proxy is configured", func() {
			It("should be used", func(ctx context.Context) {
				proxy := TestHTTPProxy()

				sut.client.Transport = &http.Transport{Proxy: proxy.ReqURL}

				_, err := sut.DownloadFile(ctx, "http://example.com")
				Expect(err).Should(HaveOccurred())

				Expect(proxy.RequestTarget()).Should(Equal("example.com"))
			})
		})

		When("download() is called directly", func() {
			BeforeEach(func() {
				server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
					rw.Header().Set("ETag", `"abc123"`)
					_, _ = rw.Write([]byte("a.com\nb.com"))
				}))
				DeferCleanup(server.Close)
			})

			It("surfaces the status code, headers and body", func(ctx context.Context) {
				resp, err := sut.download(ctx, server.URL, nil)
				Expect(err).Should(Succeed())
				Expect(resp.statusCode).Should(Equal(http.StatusOK))
				Expect(resp.header.Get("ETag")).Should(Equal(`"abc123"`))

				DeferCleanup(resp.body.Close)
				buf := new(strings.Builder)
				_, err = io.Copy(buf, resp.body)
				Expect(err).Should(Succeed())
				Expect(buf.String()).Should(Equal("a.com\nb.com"))
			})

			It("returns a 304 with nil body when the server reports not-modified", func(ctx context.Context) {
				condServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
					Expect(req.Header.Get("If-None-Match")).Should(Equal(`"abc123"`))
					rw.WriteHeader(http.StatusNotModified)
				}))
				DeferCleanup(condServer.Close)

				resp, err := sut.download(ctx, condServer.URL, http.Header{"If-None-Match": {`"abc123"`}})
				Expect(err).Should(Succeed())
				Expect(resp.statusCode).Should(Equal(http.StatusNotModified))
				Expect(resp.body).Should(BeNil())
			})
		})
	})
})
