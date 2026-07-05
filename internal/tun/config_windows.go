//go:build windows

package tun

import (
	"fmt"
)

// configureInterface configures a Wintun adapter with netsh. Windows has no
// per-interface peer-address concept as clean as BSD/Linux, so the local
// address is assigned with a /24 mask; both endpoints must therefore live in
// the same /24 subnet (e.g. 10.44.0.1 and 10.44.0.2). A host route to the peer
// is added to guarantee reachability.
func configureInterface(name, localIP, peerIP string, mtu int) error {
	if err := runCmd("netsh", "interface", "ip", "set", "address",
		fmt.Sprintf("name=%s", name), "source=static",
		fmt.Sprintf("addr=%s", localIP), "mask=255.255.255.0"); err != nil {
		return err
	}
	if err := runCmd("netsh", "interface", "ipv4", "set", "subinterface",
		name, fmt.Sprintf("mtu=%d", mtu), "store=active"); err != nil {
		return err
	}
	// Host route to the peer over this interface (metric 1). Best-effort: the
	// /24 assignment above already makes the peer on-link.
	_ = runCmd("netsh", "interface", "ipv4", "add", "route",
		peerIP+"/32", name, "metric=1", "store=active")
	return nil
}
