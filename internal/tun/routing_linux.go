//go:build linux

package tun

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// buildRoutingSteps builds the reversible host-networking steps for a role on
// Linux, using iproute2 and iptables.
func buildRoutingSteps(role Role, p HostNetParams) ([]step, error) {
	switch role {
	case RoleClient:
		return linuxClientSteps(p), nil
	case RoleGateway:
		return linuxGatewaySteps(p)
	default:
		return nil, fmt.Errorf("tun: unsupported role %d", role)
	}
}

// linuxClientSteps installs a split default route (0.0.0.0/1 + 128.0.0.0/1) via
// the peer over the tunnel. The two /1 routes override the real default without
// deleting it, so more-specific connected routes (e.g. the LAN the VARA modem
// lives on) keep working and the change is trivially reverted.
func linuxClientSteps(p HostNetParams) []step {
	var steps []step
	for _, cidr := range splitDefaultCIDRs {
		steps = append(steps, step{
			apply: hostCmd{"ip", []string{"route", "add", cidr, "via", p.PeerIP, "dev", p.TunName}},
			undo:  hostCmd{"ip", []string{"route", "del", cidr, "via", p.PeerIP, "dev", p.TunName}},
			desc:  "client default route " + cidr,
		})
	}
	return steps
}

// linuxGatewaySteps enables IPv4 forwarding (saving the prior value) and installs
// MASQUERADE + FORWARD rules so the client's traffic egresses via the WAN
// interface with ordinary source NAT.
func linuxGatewaySteps(p HostNetParams) ([]step, error) {
	wan := p.WANIface
	if wan == "" {
		detected, err := linuxDefaultIface()
		if err != nil {
			return nil, fmt.Errorf("tun: detect WAN interface (set --wan-iface): %w", err)
		}
		wan = detected
	}
	prevForward, err := readIPForward()
	if err != nil {
		return nil, fmt.Errorf("tun: read net.ipv4.ip_forward: %w", err)
	}
	return []step{
		{
			apply: hostCmd{"sysctl", []string{"-w", "net.ipv4.ip_forward=1"}},
			undo:  hostCmd{"sysctl", []string{"-w", "net.ipv4.ip_forward=" + prevForward}},
			desc:  "enable ip_forward (was " + prevForward + ")",
		},
		{
			apply: hostCmd{"iptables", []string{"-t", "nat", "-A", "POSTROUTING", "-o", wan, "-j", "MASQUERADE"}},
			undo:  hostCmd{"iptables", []string{"-t", "nat", "-D", "POSTROUTING", "-o", wan, "-j", "MASQUERADE"}},
			desc:  "nat masquerade out " + wan,
		},
		{
			apply: hostCmd{"iptables", []string{"-A", "FORWARD", "-i", p.TunName, "-o", wan, "-j", "ACCEPT"}},
			undo:  hostCmd{"iptables", []string{"-D", "FORWARD", "-i", p.TunName, "-o", wan, "-j", "ACCEPT"}},
			desc:  "forward " + p.TunName + " -> " + wan,
		},
		{
			apply: hostCmd{"iptables", []string{"-A", "FORWARD", "-i", wan, "-o", p.TunName, "-m", "state", "--state", "RELATED,ESTABLISHED", "-j", "ACCEPT"}},
			undo:  hostCmd{"iptables", []string{"-D", "FORWARD", "-i", wan, "-o", p.TunName, "-m", "state", "--state", "RELATED,ESTABLISHED", "-j", "ACCEPT"}},
			desc:  "forward " + wan + " -> " + p.TunName + " (established)",
		},
	}, nil
}

// splitDefaultCIDRs are the two halves of the IPv4 space; installing routes for
// both overrides the default route without replacing it.
var splitDefaultCIDRs = []string{"0.0.0.0/1", "128.0.0.0/1"}

// readIPForward returns the current net.ipv4.ip_forward value ("0" or "1").
func readIPForward() (string, error) {
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "0", nil
	}
	return v, nil
}

// linuxDefaultIface returns the interface backing the current default route.
func linuxDefaultIface() (string, error) {
	out, err := exec.Command("ip", "-o", "route", "show", "default").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return parseDefaultIface(string(out))
}

// parseDefaultIface extracts the "dev <iface>" interface from `ip route show
// default` output. It is split out from the command call so it can be unit
// tested.
func parseDefaultIface(out string) (string, error) {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i, f := range fields {
			if f == "dev" && i+1 < len(fields) {
				return fields[i+1], nil
			}
		}
	}
	return "", fmt.Errorf("no default route found in %q", strings.TrimSpace(out))
}
