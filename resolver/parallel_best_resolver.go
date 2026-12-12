package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"slices"
	"sync/atomic"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
)

const (
	upstreamDefaultCfgName    = config.UpstreamDefaultCfgName
	parallelResolverType      = "parallel_best"
	randomResolverType        = "random"
	parallelBestResolverCount = 2
)

// ParallelBestResolver delegates the DNS message to 2 upstream resolvers and returns the fastest answer
type ParallelBestResolver struct {
	configurable[*config.UpstreamGroup]
	typed

	resolvers atomic.Pointer[[]*upstreamResolverStatus]

	resolverCount              int
	retryWithDifferentResolver bool
}

// noErrorTime marks an upstream that has not failed yet.
const noErrorTime = math.MinInt64

type upstreamResolverStatus struct {
	resolver Resolver

	// clockBase anchors the error timestamps of this upstream. Elapsed times are
	// measured against the monotonic clock, so a wall-clock adjustment cannot
	// distort the error window.
	clockBase time.Time

	// lastErrorTime is the offset in nanoseconds between clockBase and the most
	// recent error. It is noErrorTime until the upstream fails.
	lastErrorTime atomic.Int64
}

func newUpstreamResolverStatus(resolver Resolver) *upstreamResolverStatus {
	status := &upstreamResolverStatus{
		resolver:  resolver,
		clockBase: time.Now(),
	}

	status.lastErrorTime.Store(noErrorTime)

	return status
}

func newUpstreamResolverStatuses(resolvers []Resolver) []*upstreamResolverStatus {
	statuses := make([]*upstreamResolverStatus, 0, len(resolvers))

	for _, r := range resolvers {
		statuses = append(statuses, newUpstreamResolverStatus(r))
	}

	return statuses
}

func (r *upstreamResolverStatus) resolve(ctx context.Context, req *model.Request) (*model.Response, error) {
	resp, err := r.resolver.Resolve(ctx, req)
	if err != nil {
		// Ignore `Canceled`: resolver lost the race, not an error
		if !errors.Is(err, context.Canceled) {
			r.lastErrorTime.Store(time.Since(r.clockBase).Nanoseconds())
		}

		return nil, fmt.Errorf("%s: %w", r.resolver, err)
	}
	if isFailure(resp) {
		r.lastErrorTime.Store(time.Since(r.clockBase).Nanoseconds())
	}

	return resp, nil
}

func (r *upstreamResolverStatus) resolveToChan(ctx context.Context, req *model.Request, ch chan<- requestResponse) {
	resp, err := r.resolve(ctx, req)

	ch <- requestResponse{
		upstream: r,
		response: resp,
		err:      err,
	}
}

type requestResponse struct {
	upstream *upstreamResolverStatus
	response *model.Response
	err      error
}

type failedUpstream struct {
	response *model.Response
	upstream *upstreamResolverStatus
}

// Configuration order chooses the failure reply, independent of response timing.
func firstConfigured(configured []*upstreamResolverStatus, a, b *failedUpstream) *failedUpstream {
	if a == nil || slices.Index(configured, b.upstream) < slices.Index(configured, a.upstream) {
		return b
	}

	return a
}

// NewParallelBestResolver creates new resolver instance
func NewParallelBestResolver(
	ctx context.Context, cfg config.UpstreamGroup, bootstrap *Bootstrap,
) (*ParallelBestResolver, error) {
	r := newParallelBestResolver(
		cfg,
		[]Resolver{bootstrap}, // if init strategy is fast, use bootstrap until init finishes
	)

	return initGroupResolvers(ctx, r, cfg, bootstrap)
}

func newParallelBestResolver(cfg config.UpstreamGroup, resolvers []Resolver) *ParallelBestResolver {
	typeName := "parallel_best"
	resolverCount := parallelBestResolverCount
	retryWithDifferentResolver := false

	if cfg.Strategy == config.UpstreamStrategyRandom {
		typeName = "random"
		resolverCount = 1
		retryWithDifferentResolver = true
	}

	r := ParallelBestResolver{
		configurable: withConfig(&cfg),
		typed:        withType(typeName),

		resolverCount:              resolverCount,
		retryWithDifferentResolver: retryWithDifferentResolver,
	}

	r.setResolvers(newUpstreamResolverStatuses(resolvers))

	return &r
}

func (r *ParallelBestResolver) setResolvers(resolvers []*upstreamResolverStatus) {
	r.resolvers.Store(&resolvers)
}

// Close releases the upstreams owned by this group.
func (r *ParallelBestResolver) Close() error {
	return closeUpstreamResolvers(*r.resolvers.Load())
}

func (r *ParallelBestResolver) Name() string {
	return r.String()
}

func (r *ParallelBestResolver) String() string {
	return formatUpstreamResolvers(r.Type(), r.cfg.Name, *r.resolvers.Load())
}

// Resolve sends the query request to multiple upstream resolvers and returns the fastest result
func (r *ParallelBestResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	ctx, logger := r.log(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	allResolvers := *r.resolvers.Load()

	if len(allResolvers) == 1 {
		resolver := allResolvers[0]
		logger.LogAttrs(ctx, slog.LevelDebug, "delegating to resolver", slog.Any("resolver", resolver.resolver))

		return resolver.resolve(ctx, request)
	}

	resolvers := pickRandom(allResolvers, r.resolverCount)

	// Only a parallel race (more than one resolver) needs a cancel context to abort the losers.
	// The random strategy queries a single resolver per attempt, so it skips this allocation.
	if len(resolvers) > 1 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithCancel(ctx)
		defer cancel() // abort requests to resolvers that lost the race
	}

	ch := make(chan requestResponse, len(resolvers))

	for _, resolver := range resolvers {
		logger.LogAttrs(ctx, slog.LevelDebug, "delegating to resolver", slog.Any("resolver", resolver.resolver))

		// Packing EDNS messages mutates OPT headers, so parallel upstreams need private messages.
		owned := *request
		owned.Req = request.Req.Copy()
		go resolver.resolveToChan(ctx, &owned, ch)
	}

	response, failure, collectedErrors := evaluateResponses(ctx, logger, ch, allResolvers, len(resolvers))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if response != nil {
		return response, nil
	}

	if r.retryWithDifferentResolver {
		return r.retryWithDifferent(ctx, logger, request, allResolvers, resolvers, failure, collectedErrors)
	}
	if failure != nil {
		return failure.response, nil
	}

	return nil, fmt.Errorf("resolution failed: %w", errors.Join(collectedErrors...))
}

func evaluateResponses(
	ctx context.Context,
	logger *slog.Logger,
	ch <-chan requestResponse,
	configured []*upstreamResolverStatus,
	asked int,
) (*model.Response, *failedUpstream, []error) {
	var collectedErrors []error
	var failure *failedUpstream

	for range asked {
		result := <-ch

		if result.err != nil {
			if logger.Enabled(ctx, slog.LevelDebug) {
				logger.LogAttrs(
					ctx,
					slog.LevelDebug,
					fmt.Sprint("resolution failed from resolver, cause: ", result.err),
					slog.Any("resolver", result.upstream.resolver),
				)
			}
			collectedErrors = append(collectedErrors, fmt.Errorf("resolver: %q error: %w", result.upstream.resolver, result.err))

			continue
		}
		if isFailure(result.response) {
			failure = firstConfigured(configured, failure,
				&failedUpstream{response: result.response, upstream: result.upstream})

			continue
		}

		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.LogAttrs(
				ctx,
				slog.LevelDebug,
				"using response from resolver",
				slog.Any("resolver", result.upstream.resolver),
				slog.Any(logFieldAnswer, util.LogAnswer(result.response.Res.Answer)),
			)
		}

		return result.response, nil, nil
	}

	return nil, failure, collectedErrors
}

func (r *ParallelBestResolver) retryWithDifferent(
	ctx context.Context, logger *slog.Logger, request *model.Request, configured, asked []*upstreamResolverStatus,
	failure *failedUpstream, firstErrors []error,
) (*model.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// second try (if retryWithDifferentResolver == true)
	resolver := weightedRandom(configured, asked)
	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("using %s as second resolver", resolver.resolver))
	}

	resp, err := resolver.resolve(ctx, request)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil || isFailure(resp) {
		if err == nil {
			failure = firstConfigured(configured, failure, &failedUpstream{response: resp, upstream: resolver})
		}
		if failure != nil {
			return failure.response, nil
		}

		return nil, fmt.Errorf("resolution retry failed: %w", errors.Join(append(firstErrors, err)...))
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

// pickRandom picks n (resolverCount) different random resolvers from the given resolver pool
func pickRandom(resolvers []*upstreamResolverStatus, resolverCount int) []*upstreamResolverStatus {
	chosenResolvers := make([]*upstreamResolverStatus, 0, resolverCount)

	for range resolverCount {
		chosenResolvers = append(chosenResolvers, weightedRandom(resolvers, chosenResolvers))
	}

	return chosenResolvers
}

// weightedRandom returns a single resolver from in (skipping excludedResolvers), weighted by
// each resolver's recent error history: a resolver that errored recently is less likely to be
// picked, recovering to full weight an hour after its last error.
//
// It uses single-pass weighted reservoir sampling (k=1), so it allocates nothing and avoids
// rebuilding a weightedrand.Chooser (choices slice + sort + totals) on every request.
func weightedRandom(in, excludedResolvers []*upstreamResolverStatus) *upstreamResolverStatus {
	const errorWindowInSec = 60

	var (
		selected *upstreamResolverStatus
		total    uint
	)

outer:
	for _, res := range in {
		for _, exclude := range excludedResolvers {
			if exclude.resolver == res.resolver {
				continue outer
			}
		}

		var weight float64 = errorWindowInSec

		if lastErrorOffset := res.lastErrorTime.Load(); lastErrorOffset != noErrorTime {
			// Time since the last error, measured on the monotonic clock.
			sinceError := time.Since(res.clockBase) - time.Duration(lastErrorOffset)
			if sinceError < time.Hour {
				// reduce weight: consider last error time
				weight = math.Max(1, weight-(errorWindowInSec-sinceError.Minutes()))
			}
		}

		w := uint(weight)
		total += w

		// reservoir step: keep res with probability w/total, which leaves every resolver
		// selected with probability proportional to its weight once the loop completes.
		if uint(rand.Intn(int(total))) < w { //nolint:gosec // pseudo-randomness is good enough
			selected = res
		}
	}

	return selected
}
