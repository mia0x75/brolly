package lists

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/util"
)

// cacheFilePath returns the on-disk path for a source URL: <dir>/<sha256hex(url)>.
func cacheFilePath(dir, url string, proxySelection ...string) string {
	identity := url
	if len(proxySelection) > 0 {
		identity = cacheIdentity(url, proxySelection[0])
	}
	sum := sha256.Sum256([]byte(identity))

	return filepath.Join(dir, hex.EncodeToString(sum[:]))
}

// openCached returns a reader over the on-disk body for link, or an error if absent.
func openCached(dir, link string, selections ...string) (io.ReadCloser, error) {
	return os.Open(cacheFilePath(dir, link, selections...))
}

// cacheValidators holds the HTTP validators last seen for a source URL.
type cacheValidators struct {
	file         os.FileInfo
	etag         string
	lastModified string
}

// cachingDownloader decorates an httpDownloader with an on-disk body cache and
// HTTP conditional requests. Validators are kept in memory only (lost on restart).
type cachingDownloader struct {
	inner *httpDownloader
	dir   string

	mu         sync.Mutex
	validators map[string]cacheValidators
}

func newCachingDownloader(inner *httpDownloader, dir string) *cachingDownloader {
	return &cachingDownloader{
		inner:      inner,
		dir:        dir,
		validators: make(map[string]cacheValidators),
	}
}

func (c *cachingDownloader) conditionalHeader(link string, selections ...string) (http.Header, *os.File) {
	selection := ""
	if len(selections) > 0 {
		selection = selections[0]
	}
	key := cacheIdentity(link, selection)
	c.mu.Lock()
	v, ok := c.validators[key]
	c.mu.Unlock()

	if !ok {
		return nil, nil
	}
	cached, err := os.Open(cacheFilePath(c.dir, link, selection))
	if err != nil {
		return nil, nil
	}
	info, err := cached.Stat()
	if err != nil || v.file == nil || !os.SameFile(v.file, info) ||
		v.file.Size() != info.Size() || !v.file.ModTime().Equal(info.ModTime()) {
		_ = cached.Close()

		return nil, nil
	}

	// Entries are stored only when at least one validator is non-empty,
	// so a present entry always yields at least one conditional header.
	h := make(http.Header, 2)
	if v.etag != "" {
		h.Set("If-None-Match", v.etag)
	}

	if v.lastModified != "" {
		h.Set("If-Modified-Since", v.lastModified)
	}

	return h, cached
}

func (c *cachingDownloader) DownloadFile(ctx context.Context, link string) (io.ReadCloser, error) {
	return c.downloadFile(ctx, link, "")
}

func (c *cachingDownloader) DownloadFileWithProxy(ctx context.Context, link, selection string) (io.ReadCloser, error) {
	return c.downloadFile(ctx, link, selection)
}

func (c *cachingDownloader) downloadFile(ctx context.Context, link, selection string) (io.ReadCloser, error) {
	header, cached := c.conditionalHeader(link, selection)
	defer func() {
		if cached != nil {
			_ = cached.Close()
		}
	}()
	resp, err := c.downloadWithSelection(ctx, link, selection, header)
	if err != nil {
		return c.staleOrError(ctx, link, selection, err)
	}

	if resp.statusCode == http.StatusNotModified {
		if body := c.serveNotModified(ctx, link, &cached); body != nil {
			return body, nil
		}
		resp, err = c.downloadWithSelection(ctx, link, selection, nil)
		if err != nil {
			return nil, err
		}
		if resp.body == nil {
			return nil, fmt.Errorf("unexpected 304 Not Modified on forced unconditional request for '%s'", util.RedactURL(link))
		}
	}

	return c.serveAndStore(link, resp, selection)
}

func (c *cachingDownloader) downloadWithSelection(
	ctx context.Context, link, selection string, header http.Header,
) (*downloadResponse, error) {
	if selection == "" || selection == config.ProxyNone {
		return c.inner.download(ctx, link, header)
	}
	client := c.inner.clientFor(selection)
	if client == nil {
		return nil, fmt.Errorf("unknown proxy profile %q", selection)
	}

	return c.inner.downloadWithClient(ctx, link, header, client)
}

func (c *cachingDownloader) staleOrError(
	ctx context.Context, link, selection string, cause error,
) (io.ReadCloser, error) {
	if ctx.Err() != nil {
		return nil, cause
	}
	_, httpFailure := errors.AsType[*httpStatusError](cause)
	_, oversized := errors.AsType[*downloadSizeError](cause)
	if httpFailure || oversized {
		return nil, cause
	}
	cached, err := openCached(c.dir, link, selection)
	if err != nil {
		return nil, cause
	}
	logger().LogAttrs(ctx, slog.LevelWarn, "download failed, using cached copy",
		slog.String("link", util.RedactURL(link)), slog.Any("error", cause))

	return cached, nil
}

func (c *cachingDownloader) serveNotModified(ctx context.Context, link string, cached **os.File) io.ReadCloser {
	if *cached == nil {
		return nil
	}
	logger().LogAttrs(ctx, slog.LevelDebug, "source not modified, using cached copy",
		slog.String("link", util.RedactURL(link)))
	body := *cached
	*cached = nil

	return body
}

func cacheIdentity(link, selection string) string {
	if selection == "" || selection == config.ProxyNone {
		return link
	}

	return link + "\x00" + selection
}

// serveAndStore stages a download until its consumer accepts the parsed source.
func (c *cachingDownloader) serveAndStore(
	link string, resp *downloadResponse, selections ...string,
) (io.ReadCloser, error) {
	selection := ""
	if len(selections) > 0 {
		selection = selections[0]
	}
	tmp, err := os.CreateTemp(c.dir, "dl-*.tmp")
	if err != nil {
		logger().Warn(
			fmt.Sprintf("cannot create temp cache file in %s, serving without caching", c.dir),
			slog.Any("error", err),
		)

		return resp.body, nil
	}

	finalPath := cacheFilePath(c.dir, link, selection)
	key := cacheIdentity(link, selection)
	etag := resp.header.Get("ETag")
	lastModified := resp.header.Get("Last-Modified")

	tw := &tolerantFileWriter{w: tmp}

	fin := &cacheFinalizer{
		body: resp.body,
		tmp:  tmp,
	}
	fin.tee = io.TeeReader(resp.body, tw)
	fin.finalize = func() {
		if tw.failed {
			// a mid-stream write error already abandoned the cache copy
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())

			return
		}

		// No fsync: the cache is regenerable disposable state. A torn write after a
		// crash is tolerated by the parser and corrected by the next refresh, so the
		// durability cost of fsync-per-download is not worth it.
		info, statErr := tmp.Stat()
		_ = tmp.Close()

		c.mu.Lock()
		defer c.mu.Unlock()

		if err := os.Rename(tmp.Name(), finalPath); err != nil {
			logger().Warn("cannot finalize cache file "+finalPath, slog.Any("error", err))
			_ = os.Remove(tmp.Name())

			return
		}

		if statErr != nil || (etag == "" && lastModified == "") {
			delete(c.validators, key)
		} else {
			c.validators[key] = cacheValidators{file: info, etag: etag, lastModified: lastModified}
		}
	}

	return fin, nil
}

// tolerantFileWriter writes to an underlying writer but never propagates a write
// error to its caller. Used with io.TeeReader so that a mid-stream disk write
// failure (e.g. the disk fills up during a download) does NOT surface as a read
// error to the list parser: the download/parse still succeeds over the network and
// only the on-disk cache copy is abandoned. The first failure is logged and sets
// failed; subsequent writes are silently skipped.
type tolerantFileWriter struct {
	w      io.Writer
	failed bool
}

func (w *tolerantFileWriter) Write(p []byte) (int, error) {
	if w.failed {
		return len(p), nil
	}

	if _, err := w.w.Write(p); err != nil {
		w.failed = true

		logger().Warn("cache write failed, abandoning on-disk copy", slog.Any("error", err))
	}

	return len(p), nil
}

// cacheFinalizer keeps failed parses from replacing the last usable download.
type cacheFinalizer struct {
	body     io.ReadCloser
	tee      io.Reader
	tmp      *os.File
	finalize func()
	done     bool
	readErr  error // A later EOF cannot make an interrupted download complete.
}

func (f *cacheFinalizer) Read(p []byte) (int, error) {
	if f.readErr != nil {
		return 0, f.readErr
	}

	n, err := f.tee.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		f.readErr = err
	}

	return n, err
}

func (f *cacheFinalizer) Commit() error {
	if !f.done {
		if _, err := io.Copy(io.Discard, f); err != nil {
			return err
		}
		f.done = true
		f.finalize()
	}

	return nil
}

func (f *cacheFinalizer) Close() error {
	err := f.body.Close()

	if !f.done {
		_ = f.tmp.Close()
		_ = os.Remove(f.tmp.Name())
	}

	return err
}

// Ensure cachingDownloader satisfies the FileDownloader interface.
var _ FileDownloader = (*cachingDownloader)(nil)
