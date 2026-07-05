//go:build linux

package tun

import "strconv"

// configureInterface uses the iproute2 `ip` command to set a point-to-point
// address and MTU and bring the link up.
func configureInterface(name, localIP, peerIP string, mtu int) error {
	if err := runCmd("ip", "addr", "add", localIP, "peer", peerIP, "dev", name); err != nil {
		return err
	}
	return runCmd("ip", "link", "set", "dev", name, "mtu", strconv.Itoa(mtu), "up")
}
