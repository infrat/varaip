//go:build darwin

package tun

import "fmt"

// buildRoutingSteps builds the reversible host-networking steps for a role on
// macOS. Client routing is supported via the `route` command; automatic
// gateway NAT (pf) is not yet automated.
func buildRoutingSteps(role Role, p HostNetParams) ([]step, error) {
	switch role {
	case RoleClient:
		return darwinClientSteps(p), nil
	case RoleGateway:
		return nil, fmt.Errorf("tun: automatic gateway NAT is not supported on macOS yet; " +
			"run varaip --role gateway on Linux, or enable pf NAT and net.inet.ip.forwarding " +
			"manually (see docs/gateway-mode.md)")
	default:
		return nil, fmt.Errorf("tun: unsupported role %d", role)
	}
}

// darwinClientSteps installs a split default route (0.0.0.0/1 + 128.0.0.0/1)
// toward the peer, overriding the real default without deleting it.
func darwinClientSteps(p HostNetParams) []step {
	var steps []step
	for _, cidr := range splitDefaultCIDRs {
		steps = append(steps, step{
			apply: hostCmd{"route", []string{"add", "-net", cidr, p.PeerIP}},
			undo:  hostCmd{"route", []string{"delete", "-net", cidr, p.PeerIP}},
			desc:  "client default route " + cidr,
		})
	}
	return steps
}

// splitDefaultCIDRs are the two halves of the IPv4 space; installing routes for
// both overrides the default route without replacing it.
var splitDefaultCIDRs = []string{"0.0.0.0/1", "128.0.0.0/1"}
