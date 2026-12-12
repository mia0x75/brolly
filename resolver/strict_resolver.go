package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
)

const (
	strictResolverType = "strict"
)

// StrictResolver delegates the DNS message strictly to the first configured upstream resolver
// if it can't provide the answer in time the next resolver is used
type StrictResolver struct {
	configurable[*config.UpstreamGroup]
	typed

	resolvers atomic.Pointer[[]*upstreamResolverStatus]
}

// NewStrictResolver creates a new strict resolver instance
func NewStrictResolver(
	ctx context.Context, cfg config.UpstreamGroup, bootstrap *Bootstrap,
) (*StrictResolver, error) {
	r := newStrictResolver(
		cfg,
		[]Resolver{bootstrap}, // if init strategy is fast, use bootstrap until init finishes
	)

	return initGroupResolvers(ctx, r, cfg, bootstrap)
}

func newStrictResolver(
	cfg config.UpstreamGroup, resolvers []Resolver,
) *StrictResolver {
	r := StrictResolver{
		configurable: withConfig(&cfg),
		typed:        withType(strictResolverType),
	}

	r.setResolvers(newUpstreamResolverStatuses(resolvers))

	return &r
}

func (r *StrictResolver) setResolvers(resolvers []*upstreamResolverStatus) {
	r.resolvers.Store(&resolvers)
}

// Close releases the upstreams owned by this group.
func (r *StrictResolver) Close() error {
	return closeUpstreamResolvers(*r.resolvers.Load())
}

func (r *StrictResolver) Name() string {
	return r.String()
}

func (r *StrictResolver) String() string {
	return formatUpstreamResolvers(strictResolverType, r.cfg.Name, *r.resolvers.Load())
}

// Resolve sends the query request in a strict order to the upstream resolvers
func (r *StrictResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	ctx, logger := r.log(ctx)
	var failures []error
	var failure *model.Response

	// start with first resolver
	for _, resolver := range *r.resolvers.Load() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.DebugContext(ctx, fmt.Sprintf("using %s as resolver", resolver.resolver))
		}

		resp, err := resolver.resolve(ctx, request)
		if err != nil {
			failures = append(failures, err)
			// log error and try next upstream
			if logger.Enabled(ctx, slog.LevelDebug) {
				logger.LogAttrs(
					ctx,
					slog.LevelDebug,
					fmt.Sprint("resolution failed from resolver, cause: ", err),
					slog.Any("resolver", resolver.resolver),
				)
			}

			continue
		}

		if isFailure(resp) {
			if failure == nil {
				failure = resp
			}

			continue
		}

		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.LogAttrs(
				ctx,
				slog.LevelDebug,
				"using response from resolver",
				slog.Any("resolver", resolver.resolver),
				slog.Any(logFieldAnswer, util.LogAnswer(resp.Res.Answer)),
			)
		}

		return resp, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if failure != nil {
		return failure, nil
	}

	return nil, errors.Join(append(failures,
		errors.New("resolution was not successful, no resolver returned an answer in time"))...)
}
