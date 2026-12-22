package resolver

import (
	"context"
	"log/slog"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
)

const healthCheckName = "healthcheck.brolly."

// HealthCheckResolver answers the health check name without contacting upstreams.
type HealthCheckResolver struct {
	NextResolver
	typed
}

func NewHealthCheckResolver() *HealthCheckResolver {
	return &HealthCheckResolver{typed: withType("health_check")}
}

func (r *HealthCheckResolver) IsEnabled() bool { return true }

func (r *HealthCheckResolver) LogConfig(*slog.Logger) {}

func (r *HealthCheckResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	if len(request.Req.Question) == 1 && dns.IsSubDomain(healthCheckName, request.Req.Question[0].Name) {
		return model.NewResponseWithRcode(request, dns.RcodeSuccess, model.ResponseTypeSPECIAL, "HEALTH CHECK"), nil
	}

	return r.next.Resolve(ctx, request)
}
