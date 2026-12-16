package lists

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/evt"
	"github.com/mia0x75/brolly/util"
)

// cacheDirPermission is used when creating the on-disk download cache directory.
const cacheDirPermission os.FileMode = 0o750

const maxDownloadBytes int64 = 64 << 20

const maxDownloadRedirects = 10

const defaultDownloadAttempts uint = 3

type downloadSizeError struct{}

func (*downloadSizeError) Error() string {
	return fmt.Sprintf("download body exceeds %d bytes", maxDownloadBytes)
}

// TransientError represents a temporary error like timeout, network errors...
type TransientError struct {
	inner error
}

func (e *TransientError) Error() string {
	return fmt.Sprintf("temporary error occurred: %v", e.inner)
}

func (e *TransientError) Unwrap() error {
	return e.inner
}

// httpStatusError represents a download that reached the server but received a
// non-success HTTP status. It is distinct from connection/timeout/DNS errors so
// callers can tell "the host answered with an error" apart from "the host was
// unreachable" (only the latter justifies falling back to a stale cached copy).
type httpStatusError struct {
	code int
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("got status code %d", e.code)
}

// FileDownloader is able to download some text file
type FileDownloader interface {
	DownloadFile(ctx context.Context, link string) (io.ReadCloser, error)
}

// httpDownloader downloads files via HTTP protocol
type httpDownloader struct {
	cfg config.Downloader

	client  http.Client
	clients map[string]*http.Client
}

type proxyFileDownloader interface {
	DownloadFileWithProxy(ctx context.Context, link, selection string) (io.ReadCloser, error)
}

func NewDownloader(
	cfg config.Downloader, transport http.RoundTripper, profiles ...map[string]config.Secret,
) FileDownloader {
	inner := newDownloader(cfg, transport, profiles...)

	if cfg.CachePath == "" {
		return inner
	}

	if err := os.MkdirAll(cfg.CachePath, cacheDirPermission); err != nil {
		logger().Warn(
			fmt.Sprintf("cannot create download cache dir %s, continuing without on-disk cache", cfg.CachePath),
			slog.Any("error", err),
		)

		return inner
	}

	return newCachingDownloader(inner, cfg.CachePath)
}

func newDownloader(
	cfg config.Downloader, transport http.RoundTripper, profiles ...map[string]config.Secret,
) *httpDownloader {
	if cfg.Attempts == 0 {
		logger().Warn("downloads.attempts is 0; using the default", "attempts", defaultDownloadAttempts)
		cfg.Attempts = defaultDownloadAttempts
	}

	d := &httpDownloader{
		cfg: cfg,

		client: http.Client{
			Transport: transport,
			Timeout:   cfg.Timeout.ToDuration(),
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= maxDownloadRedirects {
					return fmt.Errorf("stopped after %d redirects", maxDownloadRedirects)
				}
				if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme == "http" {
					return errors.New("redirect from HTTPS to HTTP is not allowed")
				}
				// Validators belong to a resource, even when redirect targets share a host.
				req.Header.Del("If-None-Match")
				req.Header.Del("If-Modified-Since")

				return nil
			},
		},
		clients: make(map[string]*http.Client),
	}
	baseTransport, isHTTP := transport.(*http.Transport)
	if !isHTTP {
		baseTransport = util.DefaultHTTPTransport()
		baseTransport.Proxy = nil
	} else if baseTransport.Proxy != nil {
		baseTransport = baseTransport.Clone()
		baseTransport.Proxy = nil
	}
	if isHTTP || transport == nil {
		d.client.Transport = baseTransport
	}
	if len(profiles) > 0 {
		for name, address := range profiles[0] {
			proxyURL, err := url.Parse(address.Reveal())
			if err == nil {
				profileTransport := baseTransport.Clone()
				profileTransport.Proxy = http.ProxyURL(proxyURL)
				profileTransport.DialContext = (&net.Dialer{}).DialContext
				d.clients[name] = d.newClient(profileTransport)
			}
		}
	}

	return d
}

func (d *httpDownloader) newClient(transport http.RoundTripper) *http.Client {
	client := d.client
	client.Transport = transport

	return &client
}

// downloadResponse is the result of a single (retried) HTTP download attempt.
type downloadResponse struct {
	statusCode int
	header     http.Header
	body       io.ReadCloser // nil iff statusCode == http.StatusNotModified
}

func (d *httpDownloader) DownloadFile(ctx context.Context, link string) (io.ReadCloser, error) {
	return d.downloadFile(ctx, link, "")
}

func (d *httpDownloader) DownloadFileWithProxy(ctx context.Context, link, selection string) (io.ReadCloser, error) {
	return d.downloadFile(ctx, link, selection)
}

func (d *httpDownloader) downloadFile(ctx context.Context, link, selection string) (io.ReadCloser, error) {
	client := d.clientFor(selection)
	if client == nil {
		return nil, fmt.Errorf("unknown proxy profile %q", selection)
	}
	resp, err := d.downloadWithClient(ctx, link, nil, client)
	if err != nil {
		return nil, err
	}

	if resp.body == nil {
		// DownloadFile never sends conditional headers, so a 304 (nil body) should be
		// impossible here; guard defensively rather than returning a nil reader.
		return nil, fmt.Errorf("unexpected 304 Not Modified for unconditional request to '%s'", util.RedactURL(link))
	}

	return resp.body, nil
}

func (d *httpDownloader) clientFor(selection string) *http.Client {
	if selection == "" || selection == config.ProxyNone {
		return &d.client
	}

	return d.clients[selection]
}

// download includes EOF in the retry budget so consumers never see a failed attempt's prefix.
func (d *httpDownloader) download(ctx context.Context, link string, reqHeader http.Header) (*downloadResponse, error) {
	return d.downloadWithClient(ctx, link, reqHeader, &d.client)
}

func (d *httpDownloader) downloadWithClient(ctx context.Context, link string, reqHeader http.Header,
	client *http.Client,
) (*downloadResponse, error) {
	var result *downloadResponse

	err := retry.Do(
		func() error {
			requestCtx, cancel := context.WithCancelCause(ctx)
			req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, link, nil)
			if err != nil {
				cancel(nil)

				return fmt.Errorf("failed to create HTTP request for '%s': %w", util.RedactURL(link), util.RedactURLError(err))
			}

			req.Header = reqHeader.Clone()
			resp, httpErr := d.requestHeaders(req, cancel, client)
			if httpErr != nil {
				cancel(nil)
				var netErr net.Error
				if errors.As(httpErr, &netErr) && netErr.Timeout() {
					return &TransientError{inner: util.RedactURLError(netErr)}
				}

				return fmt.Errorf("HTTP request to '%s' failed: %w", util.RedactURL(link), util.RedactURLError(httpErr))
			}
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotModified {
				// An error body can be arbitrarily large or never finish; do not drain it just for connection reuse.
				_ = resp.Body.Close()
				cancel(nil)

				return &httpStatusError{code: resp.StatusCode}
			}
			result, err = d.stageResponse(requestCtx, resp, cancel)

			return err
		},
		retry.Context(ctx),
		retry.Attempts(d.cfg.Attempts),
		retry.DelayType(retry.FixedDelay),
		retry.Delay(d.cfg.Cooldown.ToDuration()),
		retry.LastErrorOnly(true),
		retry.OnRetry(d.logRetry(link)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to download file from '%s': %w", util.RedactURL(link), err)
	}

	return result, nil
}

func (d *httpDownloader) stageResponse(ctx context.Context, resp *http.Response,
	cancel context.CancelCauseFunc,
) (*downloadResponse, error) {
	result := &downloadResponse{statusCode: resp.StatusCode, header: resp.Header}
	if resp.StatusCode == http.StatusNotModified {
		_ = resp.Body.Close()
		cancel(nil)

		return result, nil
	}
	if resp.ContentLength > maxDownloadBytes {
		_ = resp.Body.Close()
		cancel(nil)

		return nil, retry.Unrecoverable(&downloadSizeError{})
	}
	body := &downloadBody{
		ReadCloser: resp.Body,
		cause:      func() error { return context.Cause(ctx) },
		cancel:     cancel,
	}
	if d.cfg.ReadTimeout > 0 {
		body.timer = time.AfterFunc(d.cfg.ReadTimeout.ToDuration(), func() { cancel(context.DeadlineExceeded) })
	}
	var err error
	result.body, err = stageDownload(body)
	if _, oversized := errors.AsType[*downloadSizeError](err); oversized {
		return nil, retry.Unrecoverable(err)
	}

	return result, err
}

// stageDownload bounds memory use while keeping failed attempts out of parsers and caches.
func stageDownload(body io.ReadCloser) (io.ReadCloser, error) {
	defer body.Close()

	file, err := os.CreateTemp("", "brolly-download-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create download staging file: %w", err)
	}
	staged := &stagedDownload{File: file}
	size, err := io.Copy(file, io.LimitReader(body, maxDownloadBytes+1))
	if size > maxDownloadBytes {
		_ = staged.Close()

		return nil, &downloadSizeError{}
	}
	if err != nil {
		_ = staged.Close()
		err = util.RedactURLError(err)
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, &TransientError{inner: err}
		}

		return nil, fmt.Errorf("read download body: %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = staged.Close()

		return nil, fmt.Errorf("rewind download staging file: %w", err)
	}

	return staged, nil
}

type stagedDownload struct {
	*os.File
}

func (s *stagedDownload) Close() error {
	err := s.File.Close()
	_ = os.Remove(s.Name())

	return err
}

func (d *httpDownloader) requestHeaders(req *http.Request, cancel context.CancelCauseFunc,
	client *http.Client,
) (*http.Response, error) {
	var timer *time.Timer
	if d.cfg.ReadHeaderTimeout > 0 {
		timer = time.AfterFunc(d.cfg.ReadHeaderTimeout.ToDuration(), func() { cancel(context.DeadlineExceeded) })
	}
	resp, err := client.Do(req)
	if timer != nil && !timer.Stop() {
		cancel(context.DeadlineExceeded)
		if resp != nil {
			_ = resp.Body.Close()
		}

		return nil, context.DeadlineExceeded
	}

	return resp, err
}

type downloadBody struct {
	io.ReadCloser

	cause  func() error
	cancel context.CancelCauseFunc
	timer  *time.Timer
}

func (b *downloadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		if b.timer != nil {
			b.timer.Stop()
		}
		if errors.Is(b.cause(), context.DeadlineExceeded) {
			return n, context.DeadlineExceeded
		}
	}

	return n, util.RedactURLError(err)
}

func (b *downloadBody) Close() error {
	if b.timer != nil {
		b.timer.Stop()
	}
	b.cancel(nil)

	return util.RedactURLError(b.ReadCloser.Close())
}

// logRetry returns a retry.OnRetry callback that logs the cause of each failed
// download attempt and emits the failed-download event.
func (d *httpDownloader) logRetry(link string) func(n uint, err error) {
	return func(n uint, err error) {
		var transientErr *TransientError

		var dnsErr *net.DNSError

		logger := logger().With("link", util.RedactURL(link)).With("attempt", fmt.Sprintf("%d/%d", n+1, d.cfg.Attempts))

		switch {
		case errors.As(err, &transientErr):
			logger.Warn(fmt.Sprintf("Temporary network err / Timeout occurred: %s", transientErr))
		case errors.As(err, &dnsErr):
			logger.Warn("Name resolution err: " + dnsErr.Err)
		default:
			logger.Warn(fmt.Sprintf("Can't download file: %s", err))
		}

		onDownloadError(link)
	}
}

func onDownloadError(link string) {
	evt.Bus().Publish(evt.CachingFailedDownloadChanged, util.RedactURL(link))
}
