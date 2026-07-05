//go:build darwin

package tun

import "strconv"

// configureInterface uses ifconfig to set point-to-point addresses and MTU on a
// utun device. macOS has no convenient native API, so shelling out is the
// pragmatic choice.
func configureInterface(name, localIP, peerIP string, mtu int) error {
	return runCmd("ifconfig", name, "inet", localIP, peerIP,
		"mtu", strconv.Itoa(mtu), "up")
}
