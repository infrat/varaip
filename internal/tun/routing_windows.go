//go:build windows

package tun

import "fmt"

// buildRoutingSteps is not yet implemented on Windows. Gateway/client routing
// automation (netsh / New-NetNat) can follow the same record-and-restore
// pattern in a future change; see docs/gateway-mode.md.
func buildRoutingSteps(role Role, p HostNetParams) ([]step, error) {
	return nil, fmt.Errorf("tun: automatic gateway/client routing is not supported on Windows yet " +
		"(configure routing/NAT manually; see docs/gateway-mode.md)")
}
