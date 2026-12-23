//go:generate go tool oapi-codegen --config=types.cfg.yaml ../docs/api/openapi.yaml
//go:generate go tool oapi-codegen --config=server.cfg.yaml ../docs/api/openapi.yaml
//go:generate go tool oapi-codegen --config=client.cfg.yaml ../docs/api/openapi.yaml

package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/stats"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
)

type httpReqCtxKey struct{}

const (
	listRefreshWriteTimeout = 2 * time.Minute
	// Reserve the ordinary request timeout to report the refresh result.
	listRefreshWorkTimeout = listRefreshWriteTimeout - 20*time.Second
)

// BlockingStatus represents the current blocking status
type BlockingStatus struct {
	// True if blocking is enabled
	Enabled bool
	// Disabled group names
	DisabledGroups []string
	// If blocking is temporarily disabled: amount of seconds until blocking will be enabled
	AutoEnableInSec int
}

// BlockingControl interface to control the blocking status
type BlockingControl interface {
	EnableBlocking(ctx context.Context)
	DisableBlocking(ctx context.Context, duration time.Duration, disableGroups []string) error
	BlockingStatus() BlockingStatus
}

// ListRefresher interface to control the list refresh
type ListRefresher interface {
	RefreshLists(ctx context.Context) error
}

type Querier interface {
	Query(
		ctx context.Context, serverHost string, clientIP net.IP, question string, qType dns.Type,
	) (*model.Response, error)
}

type CacheControl interface {
	FlushCaches(ctx context.Context)
}

// StatsProvider exposes the in-memory statistics snapshot.
type StatsProvider interface {
	// StatsEnabled reports whether statistics collection is active.
	StatsEnabled() bool
	// Stats returns the current snapshot.
	Stats() stats.Result
}

func RegisterOpenAPIEndpoints(router chi.Router, impl StrictServerInterface) {
	middleware := []StrictMiddlewareFunc{ctxWithHTTPRequestMiddleware}

	HandlerFromMuxWithBaseURL(NewStrictHandler(impl, middleware), router.With(validateRawQuery, limitQueryBody), "/api")
}

func validateRawQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// URL.Query drops malformed entries, which could turn a limited action into an unrestricted one.
		if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
			http.Error(w, "Invalid query parameters", http.StatusBadRequest)

			return
		}
		next.ServeHTTP(w, r)
	})
}

func ctxWithHTTPRequestMiddleware(handler StrictHandlerFunc, operationID string) StrictHandlerFunc {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (response any, err error) {
		if operationID == "ListRefresh" {
			err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(listRefreshWriteTimeout))
			if err != nil && !errors.Is(err, http.ErrNotSupported) {
				return ListRefresh500TextResponse("can't set list refresh response deadline"), nil
			}
		}
		ctx = context.WithValue(ctx, httpReqCtxKey{}, r)

		return handler(ctx, w, r, request)
	}
}

type OpenAPIInterfaceImpl struct {
	control        BlockingControl
	querier        Querier
	refresher      ListRefresher
	cacheControl   CacheControl
	stats          StatsProvider
	trustedProxies []*net.IPNet
}

func NewOpenAPIInterfaceImpl(control BlockingControl,
	querier Querier,
	refresher ListRefresher,
	cacheControl CacheControl,
	statsProvider StatsProvider,
	trustedProxies ...*net.IPNet,
) *OpenAPIInterfaceImpl {
	return &OpenAPIInterfaceImpl{
		control:        control,
		querier:        querier,
		refresher:      refresher,
		cacheControl:   cacheControl,
		stats:          statsProvider,
		trustedProxies: trustedProxies,
	}
}

func (i *OpenAPIInterfaceImpl) DisableBlocking(ctx context.Context,
	request DisableBlockingRequestObject,
) (DisableBlockingResponseObject, error) {
	var (
		duration time.Duration
		groups   []string
		err      error
	)

	if request.Params.Duration != nil {
		duration, err = time.ParseDuration(*request.Params.Duration)
		if err != nil {
			return DisableBlocking400TextResponse(log.EscapeInput(err.Error())), nil
		}
	}

	if request.Params.Groups != nil && len(*request.Params.Groups) > 0 {
		groups = strings.Split(*request.Params.Groups, ",")
	}

	err = i.control.DisableBlocking(ctx, duration, groups)
	if err != nil {
		return DisableBlocking400TextResponse(log.EscapeInput(err.Error())), nil
	}

	return DisableBlocking200Response{}, nil
}

func (i *OpenAPIInterfaceImpl) EnableBlocking(ctx context.Context, _ EnableBlockingRequestObject,
) (EnableBlockingResponseObject, error) {
	i.control.EnableBlocking(ctx)

	return EnableBlocking200Response{}, nil
}

func (i *OpenAPIInterfaceImpl) BlockingStatus(_ context.Context, _ BlockingStatusRequestObject,
) (BlockingStatusResponseObject, error) {
	blStatus := i.control.BlockingStatus()

	result := ApiBlockingStatus{
		Enabled: blStatus.Enabled,
	}

	if blStatus.AutoEnableInSec > 0 {
		result.AutoEnableInSec = &blStatus.AutoEnableInSec
	}

	if len(blStatus.DisabledGroups) > 0 {
		result.DisabledGroups = &blStatus.DisabledGroups
	}

	return BlockingStatus200JSONResponse(result), nil
}

func (i *OpenAPIInterfaceImpl) ListRefresh(ctx context.Context,
	_ ListRefreshRequestObject,
) (ListRefreshResponseObject, error) {
	ctx, cancel := context.WithTimeout(ctx, listRefreshWorkTimeout)
	defer cancel()

	err := i.refresher.RefreshLists(ctx)
	if err != nil {
		return ListRefresh500TextResponse(log.EscapeInput(err.Error())), nil
	}

	return ListRefresh200Response{}, nil
}

func (i *OpenAPIInterfaceImpl) Query(ctx context.Context, request QueryRequestObject) (QueryResponseObject, error) {
	if request.Body == nil || request.Body.Query == "" {
		return Query400TextResponse("query must not be empty"), nil
	}
	question := dns.Fqdn(request.Body.Query)
	var wireName [maxDNSWireNameBytes]byte
	if _, err := dns.PackDomainName(question, wireName[:], 0, nil, false); err != nil {
		return Query400TextResponse(fmt.Sprintf("invalid DNS name: %v", err)), nil
	}

	qType := dns.Type(dns.StringToType[request.Body.Type])
	if qType == dns.Type(dns.TypeNone) {
		return Query400TextResponse(fmt.Sprintf("unknown query type '%s'", request.Body.Type)), nil
	}

	var (
		serverHost string
		clientIP   net.IP
	)

	httpReq, ok := ctx.Value(httpReqCtxKey{}).(*http.Request)
	if ok {
		serverHost = httpReq.Host
		clientIP = util.HTTPClientIP(httpReq, i.trustedProxies...)
	}

	resp, err := i.querier.Query(ctx, serverHost, clientIP, question, qType)
	if errors.Is(err, model.ErrRateLimited) {
		return Query429TextResponse("rate limit exceeded"), nil
	}

	if err != nil {
		return nil, fmt.Errorf("query failed for '%s' (type %s): %w", request.Body.Query, request.Body.Type, err)
	}

	answers := make([]string, len(resp.Res.Answer))
	for j, answer := range resp.Res.Answer {
		answers[j] = util.AnswerToString([]dns.RR{answer})
	}

	result := Query200JSONResponse{
		Answers:      answers,
		Reason:       resp.Reason,
		ResponseType: resp.RType.String(),
		Response:     util.AnswerToString(resp.Res.Answer),
		ReturnCode:   dns.RcodeToString[resp.Res.Rcode],
	}
	if resp.Diagnostics != nil {
		if resp.Diagnostics.Upstream != "" {
			result.Upstream = &resp.Diagnostics.Upstream
		}
		if matches := toAPIRuleMatches(resp.Diagnostics.Matches); len(matches) != 0 {
			result.Matches = &matches
		}
	}

	return result, nil
}

func toAPIRuleMatches(matches []model.RuleMatch) []ApiRuleMatch {
	apiMatches := make([]ApiRuleMatch, len(matches))
	for i, match := range matches {
		apiMatches[i] = ApiRuleMatch{
			Group: match.Group, ListType: match.ListType, Rule: match.Rule,
			RuleType: match.RuleType, Source: match.Source,
		}
	}

	return apiMatches
}

func (i *OpenAPIInterfaceImpl) CacheFlush(ctx context.Context,
	_ CacheFlushRequestObject,
) (CacheFlushResponseObject, error) {
	i.cacheControl.FlushCaches(ctx)

	return CacheFlush200Response{}, nil
}

func (i *OpenAPIInterfaceImpl) GetStats(_ context.Context, _ GetStatsRequestObject,
) (GetStatsResponseObject, error) {
	if i.stats == nil || !i.stats.StatsEnabled() {
		return GetStats503TextResponse("statistics are disabled"), nil
	}

	return GetStats200JSONResponse(toAPIStats(i.stats.Stats())), nil
}

func toAPIStats(r stats.Result) ApiStats {
	return ApiStats{
		Start: r.Start,
		End:   r.End,
		Summary: ApiStatsSummary{
			Queries:       r.Summary.Queries,
			Cached:        r.Summary.Cached,
			Forwarded:     r.Summary.Forwarded,
			Blocked:       r.Summary.Blocked,
			Filtered:      r.Summary.Filtered,
			Local:         r.Summary.Local,
			Dropped:       r.Summary.Dropped,
			Errors:        r.Summary.Errors,
			AvgResponseMs: r.Summary.AvgResponseMs,
			CacheHitRate:  r.Summary.CacheHitRate,
		},
		ByResponseType:    r.ByResponseType,
		ByQueryType:       r.ByQueryType,
		ByResponseCode:    r.ByResponseCode,
		PerHour:           toAPIHourPoints(r.PerHour),
		TopDomains:        toAPINameCounts(r.TopDomains),
		TopBlockedDomains: toAPINameCounts(r.TopBlockedDomains),
		TopClients:        toAPINameCounts(r.TopClients),
		Lists: ApiListCounts{
			Denylist:  r.Lists.Denylist,
			Allowlist: r.Lists.Allowlist,
		},
		Cache: ApiCacheStats{Entries: r.CacheEntries},
	}
}

func toAPINameCounts(in []stats.NameCount) []ApiNameCount {
	out := make([]ApiNameCount, 0, len(in))
	for _, nc := range in {
		out = append(out, ApiNameCount{Name: nc.Name, Count: nc.Count})
	}

	return out
}

func toAPIHourPoints(in []stats.HourPoint) []ApiHourPoint {
	out := make([]ApiHourPoint, 0, len(in))
	for _, p := range in {
		out = append(out, ApiHourPoint{
			Hour: p.Hour, Queries: p.Queries, Cached: p.Cached, Blocked: p.Blocked, Filtered: p.Filtered,
		})
	}

	return out
}
