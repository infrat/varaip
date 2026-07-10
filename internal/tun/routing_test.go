package tun

import "testing"

// TestConfigureHostNetworkPeerNoop verifies the default peer role makes no host
// changes and returns a usable no-op cleanup.
func TestConfigureHostNetworkPeerNoop(t *testing.T) {
	cleanup, err := ConfigureHostNetwork(RolePeer, HostNetParams{
		TunName: "vara0", LocalIP: "10.44.0.1", PeerIP: "10.44.0.2",
	})
	if err != nil {
		t.Fatalf("peer role should not error: %v", err)
	}
	if cleanup == nil {
		t.Fatal("cleanup must not be nil")
	}
	cleanup() // must not panic
}
