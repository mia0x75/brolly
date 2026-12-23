package resolver

import (
	"context"
	"fmt"
	"log/slog"
	"net"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
)

// https://www.rfc-editor.org/rfc/rfc7871.html#section-6
const (
	ecsSourceScope = uint8(0)

	ecsMaskIPv4 = uint8(net.IPv4len * 8)
	ecsMaskIPv6 = uint8(net.IPv6len * 8)
)

// https://www.iana.org/assignments/address-family-numbers/address-family-numbers.xhtml
const (
	ecsFamilyIPv4 = uint16(iota + 1)
	ecsFamilyIPv6
)

// ECSMask is an interface for all ECS subnet masks as type constraint for generics
type ECSMask interface {
	config.ECSv4Mask | config.ECSv6Mask
}

// ECSClientResolver adopts the EDNS Client Subnet address of a request as the internal
// client IP (the ecs.useAsClient option).
type ECSClientResolver struct {
	configurable[*config.ECS]
	NextResolver
	typed
}

// NewECSClientResolver creates a new resolver instance which uses the ECS subnet as client IP
func NewECSClientResolver(cfg config.ECS) ChainedResolver {
	return &ECSClientResolver{
		configurable: withConfig(&cfg),
		typed:        withType("ecs_as_client"),
	}
}

// Resolve adopts the request's full-prefix EDNS Client Subnet address as the internal
// client IP (when ecs.useAsClient is enabled) and delegates to the next resolver.
//
// It must run above the client-name lookup and the cache so the ECS-derived client identity
// is used for those features and survives cache hits (the cache short-circuits the chain on a
// hit, so anything below it never runs for cached answers).
func (r *ECSClientResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	if r.cfg.UseAsClient {
		_, logger := r.log(ctx)

		// A full prefix (/32 for IPv4, /128 for IPv6) identifies a single client, so the
		// subnet address can stand in for the connecting client's IP.
		so := util.GetEdns0Option[*dns.EDNS0_SUBNET](request.Req)
		if so != nil && so.Address != nil && ((so.Family == ecsFamilyIPv4 && so.SourceNetmask == ecsMaskIPv4) ||
			(so.Family == ecsFamilyIPv6 && so.SourceNetmask == ecsMaskIPv6)) {
			if logger.Enabled(ctx, slog.LevelDebug) {
				logger.DebugContext(ctx, fmt.Sprintf("using request's edns0 address as internal client IP: %s", so.Address))
			}
			request.ClientIP = so.Address
		}
	}

	return r.next.Resolve(ctx, request)
}

// IsEnabled implements `config.Configurable`.
func (r *ECSClientResolver) IsEnabled() bool {
	return r.cfg.UseAsClient
}

// LogConfig implements `config.Configurable`.
func (r *ECSClientResolver) LogConfig(logger *slog.Logger) {
	logger.Info(fmt.Sprintf("use ECS subnet as client = %t", r.cfg.UseAsClient))
}

// ECSResolver is responsible for adding the EDNS Client Subnet information as EDNS0 option.
type ECSResolver struct {
	configurable[*config.ECS]
	NextResolver
	typed
}

// NewECSResolver creates new resolver instance which adds the subnet information as EDNS0 option
func NewECSResolver(cfg config.ECS) ChainedResolver {
	return &ECSResolver{
		configurable: withConfig(&cfg),
		typed:        withType("extended_client_subnet"),
	}
}

// Resolve adds, forwards or removes the EDNS Client Subnet option on the request before it is
// sent upstream. Adopting the ECS subnet as the internal client IP (ecs.useAsClient) is handled
// separately by the ECSClientResolver, which runs above the client-name lookup and the cache.
func (r *ECSResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	_, logger := r.log(ctx)
	subnet := upstreamOption(r.cfg, request)
	so := util.GetEdns0Option[*dns.EDNS0_SUBNET](request.Req)
	if ecsSubnetEqual(so, subnet) {
		return r.next.Resolve(ctx, request)
	}

	// The original request may be used again by DNSSEC or DNS64; only the upstream copy gets an ECS option.
	sent := *request
	sent.Req = request.Req.Copy()
	request = &sent
	if subnet == nil {
		logger.DebugContext(ctx, "remove edns0 subnet option")
		util.RemoveEdns0OptionKeepRecord[*dns.EDNS0_SUBNET](request.Req)
	} else {
		logger.DebugContext(ctx, "set edns0 subnet option")
		util.SetEdns0Option(request.Req, subnet)
	}

	return r.next.Resolve(ctx, request)
}

func upstreamOption(cfg *config.ECS, request *model.Request) *dns.EDNS0_SUBNET {
	option := util.GetEdns0Option[*dns.EDNS0_SUBNET](request.Req)
	if !cfg.IsEnabled() || option != nil && option.SourceNetmask == 0 {
		return inQuery(option)
	}

	if !cfg.Forward {
		option = nil
	}
	var address net.IP
	family := uint16(0)
	if cfg.UseAsClient && option != nil && option.Address != nil &&
		((option.Family == ecsFamilyIPv4 && option.SourceNetmask == ecsMaskIPv4) ||
			(option.Family == ecsFamilyIPv6 && option.SourceNetmask == ecsMaskIPv6)) {
		address, family = option.Address, option.Family
	} else if option != nil && option.Address != nil {
		address, family = option.Address, option.Family
	} else if ip := request.ClientIP.To4(); ip != nil {
		address, family = ip, ecsFamilyIPv4
	} else if ip := request.ClientIP.To16(); ip != nil {
		address, family = ip, ecsFamilyIPv6
	}

	if family == ecsFamilyIPv4 && cfg.IPv4Mask > 0 {
		masked, err := maskIP(address, cfg.IPv4Mask)
		if err == nil {
			return newEdnsSubnetOption(masked, family, cfg.IPv4Mask)
		}
	}
	if family == ecsFamilyIPv6 && cfg.IPv6Mask > 0 {
		masked, err := maskIP(address, cfg.IPv6Mask)
		if err == nil {
			return newEdnsSubnetOption(masked, family, cfg.IPv6Mask)
		}
	}

	return inQuery(option)
}

func inQuery(option *dns.EDNS0_SUBNET) *dns.EDNS0_SUBNET {
	if option == nil || option.SourceScope == ecsSourceScope {
		return option
	}

	queryOption := *option
	queryOption.SourceScope = ecsSourceScope

	return &queryOption
}

// withoutAddress returns a prefix-0 ECS option with the address family of the upstream transport.
func withoutAddress(to net.IP) *dns.EDNS0_SUBNET {
	if to.To4() != nil {
		return &dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET, Family: ecsFamilyIPv4, Address: net.IPv4zero.To4()}
	}

	return &dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET, Family: ecsFamilyIPv6, Address: net.IPv6zero}
}

// sentTo returns query with a prefix-0 ECS option normalized for the upstream address family.
func sentTo(query *dns.Msg, to net.IP) *dns.Msg {
	option := util.GetEdns0Option[*dns.EDNS0_SUBNET](query)
	if option == nil || option.SourceNetmask > 0 {
		return query
	}

	sent := query.Copy()
	util.SetEdns0Option(sent, withoutAddress(to))

	return sent
}

// refusedSubnet returns the query's ECS option when reply refuses a query with a non-zero prefix.
func refusedSubnet(query, reply *dns.Msg) *dns.EDNS0_SUBNET {
	sent := util.GetEdns0Option[*dns.EDNS0_SUBNET](query)
	if reply == nil || reply.Rcode != dns.RcodeRefused || sent == nil || sent.SourceNetmask == 0 {
		return nil
	}

	return sent
}

// forSubnetAlone scopes a successful retry reply to the query's exact prefix so its answer is not
// reused for other subnets.
func forSubnetAlone(reply *dns.Msg, subnet *dns.EDNS0_SUBNET) {
	if util.IsFailureRcode(reply.Rcode) {
		return
	}

	scope := ecsMaskIPv6
	if subnet.Family == ecsFamilyIPv4 {
		scope = ecsMaskIPv4
	}

	if subnet.SourceNetmask < scope {
		scope = subnet.SourceNetmask + 1
	}

	option := *subnet
	option.SourceScope = scope
	util.SetEdns0Option(reply, &option)
}

func ecsSubnetEqual(left, right *dns.EDNS0_SUBNET) bool {
	if left == nil || right == nil {
		return left == right
	}

	return left.Family == right.Family && left.SourceNetmask == right.SourceNetmask &&
		left.Address.Equal(right.Address) && left.SourceScope == right.SourceScope
}

// maskIP masks the IP with the given mask and return an error if the mask is invalid
func maskIP[maskType ECSMask](ip net.IP, mask maskType) (net.IP, error) {
	address, bits := ip.To16(), int(ecsMaskIPv6)
	if _, ipv4 := any(mask).(config.ECSv4Mask); ipv4 {
		address, bits = ip.To4(), int(ecsMaskIPv4)
	}
	subnet := net.CIDRMask(int(mask), bits)
	if address == nil || subnet == nil {
		return nil, fmt.Errorf("no ECS mask of %d bits for IP %s", mask, ip)
	}

	return address.Mask(subnet), nil
}

// newEdnsSubnetOption( creates a new EDNS0 subnet option with the given IP, family and mask
func newEdnsSubnetOption[maskType ECSMask](ip net.IP, family uint16, mask maskType) *dns.EDNS0_SUBNET {
	return &dns.EDNS0_SUBNET{
		Code:          dns.EDNS0SUBNET,
		SourceScope:   ecsSourceScope,
		Family:        family,
		SourceNetmask: uint8(mask),
		Address:       ip,
	}
}
