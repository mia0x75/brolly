package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
)

const (
	upstreamTreeResolverType = "upstream_tree"
)

type UpstreamTreeResolver struct {
	configurable[*config.Upstreams]
	typed

	branches map[string]Resolver
	cidrs    []clientCIDR[string]
}

func NewUpstreamTreeResolver(ctx context.Context, cfg config.Upstreams, bootstrap *Bootstrap) (Resolver, error) {
	if len(cfg.Groups[upstreamDefaultCfgName]) == 0 {
		return nil, fmt.Errorf("no external DNS resolvers configured as default upstream resolvers. "+
			"Please configure at least one under '%s' configuration name", upstreamDefaultCfgName)
	}

	branches, err := createUpstreamBranches(ctx, cfg, bootstrap)
	if err != nil {
		return nil, err
	}

	if len(branches) == 1 {
		for _, r := range branches {
			return r, nil
		}
	}

	// return resolver that forwards request to specific resolver branch depending on the client
	r := UpstreamTreeResolver{
		configurable: withConfig(&cfg),
		typed:        withType(upstreamTreeResolverType),

		branches: branches,
	}
	for group := range branches {
		if _, network, err := net.ParseCIDR(group); err == nil {
			r.cidrs = append(r.cidrs, clientCIDR[string]{ipNet: network, value: group})
		}
	}

	return &r, nil
}

func createUpstreamBranches(
	ctx context.Context, cfg config.Upstreams, bootstrap *Bootstrap,
) (map[string]Resolver, error) {
	// Each branch verifies its upstreams with a test query, so building them one
	// after the other makes startup the sum of every group's latency. The groups
	// are independent of each other and are therefore initialised concurrently.
	groups := make([]string, 0, len(cfg.Groups))
	groupUpstreams := make([][]config.Upstream, 0, len(cfg.Groups))

	for group, upstreams := range cfg.Groups {
		groups = append(groups, group)
		groupUpstreams = append(groupUpstreams, upstreams)
	}

	resolvers := make([]Resolver, len(groups))
	errs := make([]error, len(groups))

	var wg sync.WaitGroup

	wg.Add(len(groups))

	for i := range groups {
		go func() {
			defer wg.Done()

			resolvers[i], errs[i] = newUpstreamGroupResolver(ctx, cfg, groups[i], groupUpstreams[i], bootstrap)
		}()
	}

	wg.Wait()

	branches := make(map[string]Resolver, len(groups))
	joinErrs := make([]error, 0, len(groups))

	for i, group := range groups {
		if errs[i] != nil {
			joinErrs = append(joinErrs, errs[i])

			continue
		}

		branches[group] = resolvers[i]
	}

	if len(joinErrs) != 0 {
		return nil, errors.Join(joinErrs...)
	}

	return branches, nil
}

func newUpstreamGroupResolver(
	ctx context.Context, cfg config.Upstreams, group string, upstreams []config.Upstream, bootstrap *Bootstrap,
) (Resolver, error) {
	groupConfig := config.NewUpstreamGroup(group, cfg, upstreams)

	var (
		resolver Resolver
		err      error
	)

	switch cfg.Strategy {
	case config.UpstreamStrategyParallelBest, config.UpstreamStrategyRandom:
		resolver, err = NewParallelBestResolver(ctx, groupConfig, bootstrap)
	case config.UpstreamStrategyStrict:
		resolver, err = NewStrictResolver(ctx, groupConfig, bootstrap)
	}

	if err != nil {
		return nil, fmt.Errorf("group %s: %w", group, err)
	}

	return resolver, nil
}

func (r *UpstreamTreeResolver) Name() string {
	return r.String()
}

// Close releases every group's upstream connections.
func (r *UpstreamTreeResolver) Close() error {
	var errs []error
	for _, branch := range r.branches {
		if err := closeResolver(branch); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (r *UpstreamTreeResolver) String() string {
	result := make([]string, 0, len(r.branches))

	for group, res := range r.branches {
		result = append(result, fmt.Sprintf("%s (%s)", group, res.Type()))
	}

	return fmt.Sprintf("%s upstreams %q", upstreamTreeResolverType, strings.Join(result, ", "))
}

func (r *UpstreamTreeResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	ctx, logger := r.log(ctx)

	group := r.upstreamGroupByClient(ctx, logger, request)

	// delegate request to group resolver
	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.LogAttrs(
			ctx,
			slog.LevelDebug,
			"delegating to resolver",
			slog.String("resolver", fmt.Sprintf("%s (%s)", group, r.branches[group].Type())),
		)
	}

	resp, err := r.branches[group].Resolve(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("upstream resolution failed for group '%s': %w", group, err)
	}

	return resp, nil
}

func (r *UpstreamTreeResolver) upstreamGroupByClient(
	ctx context.Context,
	logger *slog.Logger,
	request *model.Request,
) string {
	groups := make([]string, 0, len(r.branches))
	clientIP := request.ClientIP.String()

	// try IP
	if _, exists := r.branches[clientIP]; exists {
		return clientIP
	}

	// try client names
	for _, name := range request.ClientNames {
		for group := range r.branches {
			if util.ClientNameMatchesGroupName(group, name) {
				groups = append(groups, group)
			}
		}
	}

	// try CIDR (only if no client name matched)
	if len(groups) == 0 {
		for _, cidr := range r.cidrs {
			if cidr.ipNet.Contains(request.ClientIP) {
				groups = append(groups, cidr.value)
			}
		}
	}

	if len(groups) > 0 {
		if len(groups) > 1 {
			// Pick the same group for every request of the client: the DNSSEC resolver keys its
			// validation cache by this group, and its sub-queries must reach the same group.
			slices.Sort(groups)

			logger.LogAttrs(
				ctx,
				slog.LevelWarn,
				"client matches multiple groups",
				slog.Any("clientNames", request.ClientNames),
				slog.String("clientIP", clientIP),
				slog.Any("groups", groups),
			)
		}

		return groups[0]
	}

	return upstreamDefaultCfgName
}
