package resolver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
)

const (
	logFieldDomain   = "domain"
	logFieldAnswer   = "answer"
	logFieldUpstream = "upstream"
	logFieldProtocol = "protocol"
	localhostName    = "localhost"
	loopbackIPv4Str  = "127.0.0.1"
)

func newRequest(question string, rType dns.Type) *model.Request {
	return &model.Request{
		Req:      util.NewMsgWithQuestion(question, rType),
		Protocol: model.RequestProtocolUDP,
	}
}

func newRequestWithClient(question string, rType dns.Type, ip string, clientNames ...string) *model.Request {
	return &model.Request{
		ClientIP:    net.ParseIP(ip),
		ClientNames: clientNames,
		Req:         util.NewMsgWithQuestion(question, rType),
		RequestTS:   time.Time{},
		Protocol:    model.RequestProtocolUDP,
	}
}

// newResponse creates a response to the given request
func newResponse(request *model.Request, rcode int, rtype model.ResponseType, reason string) *model.Response {
	response := new(dns.Msg)
	response.SetReply(request.Req)
	response.Rcode = rcode

	return &model.Response{
		Res:    response,
		RType:  rtype,
		Reason: reason,
	}
}

func newRequestWithClientID(question string, rType dns.Type, ip, requestClientID string) *model.Request {
	return &model.Request{
		ClientIP:        net.ParseIP(ip),
		RequestClientID: requestClientID,
		Req:             util.NewMsgWithQuestion(question, rType),
		RequestTS:       time.Time{},
		Protocol:        model.RequestProtocolUDP,
	}
}

// Resolver generic interface for all resolvers
type Resolver interface {
	config.Configurable
	fmt.Stringer

	// Type returns a short, user-friendly, name for the resolver.
	//
	// It should be the same for all instances of a specific Resolver type.
	Type() string

	// Resolve performs resolution of a DNS request
	Resolve(ctx context.Context, req *model.Request) (*model.Response, error)
}

// ChainedResolver represents a resolver, which can delegate result to the next one
type ChainedResolver interface {
	Resolver

	// Next sets the next resolver
	Next(n Resolver)

	// GetNext returns the next resolver
	GetNext() Resolver
}

// NextResolver is the base implementation of ChainedResolver
type NextResolver struct {
	next Resolver
}

// Next sets the next resolver
func (r *NextResolver) Next(n Resolver) {
	r.next = n
}

// GetNext returns the next resolver
func (r *NextResolver) GetNext() Resolver {
	return r.next
}

// NamedResolver is a resolver with a special name
type NamedResolver interface {
	// Name returns the full name of the resolver
	Name() string
}

// Chain creates a chain of resolvers
func Chain(resolvers ...Resolver) ChainedResolver {
	for i, res := range resolvers {
		if i+1 < len(resolvers) {
			if cr, ok := res.(ChainedResolver); ok {
				cr.Next(resolvers[i+1])
			}
		}
	}

	//nolint:forcetypeassert // all resolvers in a chain implement ChainedResolver by construction
	return resolvers[0].(ChainedResolver)
}

func GetFromChainWithType[T any](resolver ChainedResolver) (result T, err error) {
	for resolver != nil {
		if result, found := resolver.(T); found {
			return result, nil
		}

		if cr, ok := resolver.GetNext().(ChainedResolver); ok {
			resolver = cr
		} else {
			break
		}
	}

	return result, errors.New("type was not found in the chain")
}

// Name returns a user-friendly name of a resolver
func Name(resolver Resolver) string {
	if named, ok := resolver.(NamedResolver); ok {
		return named.Name()
	}

	return resolver.Type()
}

// ForEach iterates over all resolvers in the chain.
//
// If resolver is not a chain, or is unlinked,
// the callback is called exactly once.
func ForEach(resolver Resolver, callback func(Resolver)) {
	for resolver != nil {
		callback(resolver)

		if chained, ok := resolver.(ChainedResolver); ok {
			resolver = chained.GetNext()
		} else {
			break
		}
	}
}

func closeResolver(resolver Resolver) error {
	var errs []error
	ForEach(resolver, func(resolver Resolver) {
		if closer, ok := resolver.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	})

	return errors.Join(errs...)
}

func closeUpstreamResolvers(resolvers []*upstreamResolverStatus) error {
	var errs []error
	for _, status := range resolvers {
		// Fast initialization borrows the server's shared bootstrap as a fallback.
		if _, borrowed := status.resolver.(*Bootstrap); borrowed {
			continue
		}

		if err := closeResolver(status.resolver); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// LogResolverConfig logs the resolver's type and config.
func LogResolverConfig(res Resolver, logger *slog.Logger) {
	// Use the type, not the full typeName, to avoid redundant information with the config
	typeName := res.Type()

	if !res.IsEnabled() {
		if logger.Enabled(context.TODO(), slog.LevelDebug) {
			logger.Debug(fmt.Sprintf("-> %s: disabled", typeName))
		}

		return
	}

	logger.Info(fmt.Sprintf("-> %s:", typeName))
	log.WithIndent(logger, "     ", res.LogConfig)
}

// Should be embedded in a Resolver to auto-implement `Resolver.Type`.
type typed struct {
	typeName string
	logger   *slog.Logger
	logAttrs []slog.Attr
}

func withType(t string, attrs ...slog.Attr) typed {
	logger := log.PrefixedLog(t)
	if len(attrs) > 0 {
		logger = log.WithAttrs(logger, attrs...)
	}

	return typed{typeName: t, logger: logger, logAttrs: slices.Clone(attrs)}
}

// Type implements `Resolver`.
func (t *typed) Type() string {
	return t.typeName
}

// String implements `fmt.Stringer`.
func (t *typed) String() string {
	return t.Type()
}

func (t *typed) log(ctx context.Context) (context.Context, *slog.Logger) {
	// The normal request path reuses a logger built once with the resolver.
	// Only explicit initialization/test loggers need a derived local logger.
	if logger, ok := log.LoggerInCtx(ctx); ok {
		logger = log.SetPrefix(logger, t.Type())
		if len(t.logAttrs) > 0 {
			logger = log.WithAttrs(logger, t.logAttrs...)
		}

		return ctx, logger
	}

	if t.logger == nil {
		return ctx, log.PrefixedLog(t.Type())
	}

	return ctx, t.logger
}

func (t *typed) logWith(ctx context.Context, wrap func(*slog.Logger) *slog.Logger) (context.Context, *slog.Logger) {
	_, logger := t.log(ctx)

	return ctx, wrap(logger)
}

// Should be embedded in a Resolver to auto-implement `config.Configurable`.
type configurable[T config.Configurable] struct {
	cfg T
}

func withConfig[T config.Configurable](cfg T) configurable[T] {
	return configurable[T]{cfg: cfg}
}

// IsEnabled implements `config.Configurable`.
func (c *configurable[T]) IsEnabled() bool {
	return c.cfg.IsEnabled()
}

// LogConfig implements `config.Configurable`.
func (c *configurable[T]) LogConfig(logger *slog.Logger) {
	c.cfg.LogConfig(logger)
}

type initializable interface {
	log(ctx context.Context) (context.Context, *slog.Logger)
	setResolvers(resolvers []*upstreamResolverStatus)
}

func initGroupResolvers[T initializable](
	ctx context.Context, r T, cfg config.UpstreamGroup, bootstrap *Bootstrap,
) (T, error) {
	init := func(ctx context.Context) error {
		resolvers, err := createGroupResolvers(ctx, cfg, bootstrap)
		if err != nil {
			return err
		}

		r.setResolvers(resolvers)

		return nil
	}

	onErr := func(err error) {
		_, logger := r.log(ctx)

		logger.LogAttrs(
			ctx,
			slog.LevelError,
			"upstream verification error, will continue to use bootstrap DNS",
			slog.Any("error", err),
		)
	}

	err := cfg.Init.Strategy.Do(ctx, init, onErr)
	if err != nil {
		var zero T

		return zero, fmt.Errorf("failed to initialize upstream group '%s' with strategy %s: %w",
			cfg.Name, cfg.Init.Strategy, err)
	}

	return r, nil
}

func createGroupResolvers(
	ctx context.Context, cfg config.UpstreamGroup, bootstrap *Bootstrap,
) ([]*upstreamResolverStatus, error) {
	upstreams := cfg.GroupUpstreams()

	// Creating an upstream resolver runs a test query against it, so doing this
	// one upstream at a time makes group initialisation the sum of every
	// upstream's latency. The upstreams are independent, so they are initialised
	// concurrently. Results are stored by index to preserve the configured order,
	// which the strict strategy relies on.
	resolvers := make([]*upstreamResolverStatus, len(upstreams))
	created := make([]bool, len(upstreams))

	var wg sync.WaitGroup

	wg.Add(len(upstreams))

	for i, upstream := range upstreams {
		go func() {
			defer wg.Done()

			resolver, err := NewUpstreamResolver(ctx, newUpstreamConfig(upstream, cfg.Upstreams), bootstrap)
			if err != nil {
				return // err was already logged
			}

			resolvers[i] = newUpstreamResolverStatus(resolver)
			created[i] = true
		}()
	}

	wg.Wait()

	valid := make([]*upstreamResolverStatus, 0, len(resolvers))

	for i, resolver := range resolvers {
		if created[i] {
			valid = append(valid, resolver)
		}
	}

	if len(valid) == 0 {
		return nil, fmt.Errorf("no valid upstream for group %s", cfg.Name)
	}

	return valid, nil
}

// logReason returns the response reason to write to logs. With log privacy
// enabled it prefers the low-cardinality reasonLabel: a blocked response's
// reason names the matched rule, which for exact-match lists is the queried
// domain. The reason itself (response data, API query answers and EDE) is
// not log output and keeps the matched rule.
func logReason(reason, reasonLabel string) string {
	if reasonLabel != "" && util.LogPrivacy.Load() {
		return reasonLabel
	}

	return reason
}

// formatUpstreamResolvers formats a list of upstream resolvers with their type and name
func formatUpstreamResolvers(typeName, name string, resolvers []*upstreamResolverStatus) string {
	upstreams := make([]string, len(resolvers))
	for i, s := range resolvers {
		upstreams[i] = s.resolver.String()
	}

	return fmt.Sprintf("%s upstreams '%s (%s)'", typeName, name, strings.Join(upstreams, ","))
}
