package resolver

import (
	"context"
	"log/slog"
	"net"
	"slices"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
)

const healthCheckName = "healthcheck.brolly."

// HealthCheckResolver answers the health check name without contacting upstreams.
type HealthCheckResolver struct {
	NextResolver
	typed

	probeOnly bool
	allowlist []*net.IPNet
}

func NewHealthCheckResolver() *HealthCheckResolver {
	return &HealthCheckResolver{typed: withType("health_check")}
}

// NewProbeResolver keeps liveness probes independent of client lookups and bucket exhaustion.
func NewProbeResolver(cfg config.RateLimit) *HealthCheckResolver {
	return &HealthCheckResolver{
		typed: withType("health_check_probe"), probeOnly: cfg.Enable, allowlist: cfg.ParsedAllowlist(),
	}
}

func (r *HealthCheckResolver) IsEnabled() bool { return true }

func (r *HealthCheckResolver) LogConfig(*slog.Logger) {}

func (r *HealthCheckResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	if request.Req.Opcode == dns.OpcodeQuery && len(request.Req.Question) == 1 &&
		dns.IsSubDomain(healthCheckName, request.Req.Question[0].Name) &&
		r.answers(request) {
		return model.NewResponseWithRcode(request, dns.RcodeSuccess, model.ResponseTypeSPECIAL, "HEALTH CHECK"), nil
	}

	return r.next.Resolve(ctx, request)
}

func (r *HealthCheckResolver) answers(request *model.Request) bool {
	if !r.probeOnly {
		return true
	}
	if request.FromHTTP {
		return false
	}

	return request.ClientIP.IsLoopback() || slices.ContainsFunc(r.allowlist, func(network *net.IPNet) bool {
		return network.Contains(request.ClientIP)
	})
}
