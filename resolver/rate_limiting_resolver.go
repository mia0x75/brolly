package resolver

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"golang.org/x/time/rate"
)

// ErrRateLimited signals that handleReq must write no response.
var ErrRateLimited = errors.New("client rate-limited")

const (
	// rateLimitBucketCap bounds the in-memory bucket store; hardcoded for v1.
	rateLimitBucketCap = 16384

	// rateLimitJanitorInterval is how often idle buckets are reclaimed.
	rateLimitJanitorInterval  = time.Minute
	rateLimitDiagnosticBuffer = 1
)

type RateLimitingResolver struct {
	configurable[*config.RateLimit]
	NextResolver
	typed

	store       *bucketStore
	clock       func() time.Time
	logger      *slog.Logger
	diagnostics chan func()
}

func NewRateLimitingResolver(ctx context.Context, cfg config.RateLimit) *RateLimitingResolver {
	r := &RateLimitingResolver{
		configurable: withConfig(&cfg),
		typed:        withType("rate-limiting"),
		clock:        time.Now,
		logger:       log.PrefixedLog("rate-limiting"),
	}
	if !cfg.IsEnabled() {
		return r
	}
	r.store = newBucketStore(rate.Limit(cfg.Rate), int(cfg.Burst), rateLimitBucketCap)
	r.store.startJanitor(ctx, rateLimitJanitorInterval)
	r.diagnostics = make(chan func(), rateLimitDiagnosticBuffer)
	go r.logDiagnostics(ctx)

	return r
}

func (r *RateLimitingResolver) Resolve(ctx context.Context, req *model.Request) (*model.Response, error) {
	if !r.IsEnabled() {
		return r.next.Resolve(ctx, req)
	}
	ip := req.ClientIP
	if ip == nil || r.isAllowlisted(ip) {
		return r.next.Resolve(ctx, req)
	}
	key := bucketKey(ip, r.cfg.IPv4Prefix, r.cfg.IPv6Prefix)
	entry, allowed := r.store.allowAt(key, r.clock())
	if allowed {
		return r.next.Resolve(ctx, req)
	}
	// entry is nil when the bucket store is full; the query is still dropped.
	r.recordDrop(ctx, req, entry)

	return nil, ErrRateLimited
}

func (r *RateLimitingResolver) isAllowlisted(ip net.IP) bool {
	for _, n := range r.cfg.ParsedAllowlist() {
		if n.Contains(ip) {
			return true
		}
	}

	return false
}

func (r *RateLimitingResolver) recordDrop(ctx context.Context, req *model.Request, e *bucketEntry) {
	if e == nil {
		return
	}
	now := r.clock().UnixNano()
	prev := e.lastLogged.Load()
	if now-prev < int64(time.Second) || !e.lastLogged.CompareAndSwap(prev, now) {
		return
	}
	if !r.logger.Enabled(ctx, slog.LevelWarn) {
		return
	}
	fields := []slog.Attr{
		slog.String("client_ip", req.ClientIP.String()),
		slog.Any(logFieldProtocol, req.Protocol),
		slog.Any("qname", util.LogQuestions(req.Req.Question)),
		slog.Float64("bucket_tokens", e.limiter.Tokens()),
	}
	if len(req.Req.Question) > 0 {
		fields = append(fields, slog.Any("qtype", req.Req.Question[0].Qtype))
	}
	record := slog.NewRecord(time.Now(), slog.LevelWarn, "dropped query", 0)
	record.AddAttrs(fields...)
	handler := r.logger.Handler()
	select {
	case r.diagnostics <- func() { _ = handler.Handle(ctx, record) }:
	default:
	}
}

func (r *RateLimitingResolver) logDiagnostics(ctx context.Context) {
	// shortcut: a blocked sink retains one worker; use a cancellable sink if it must exit at shutdown.
	for {
		select {
		case diagnostic := <-r.diagnostics:
			if ctx.Err() != nil {
				return
			}
			diagnostic()
		case <-ctx.Done():
			return
		}
	}
}
