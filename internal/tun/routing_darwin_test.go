//go:build darwin

package tun

import (
	"strings"
	"testing"
)

func TestDarwinClientSteps(t *testing.T) {
	steps := darwinClientSteps(HostNetParams{TunName: "utun4", PeerIP: "10.44.0.1"})
	if len(steps) != 2 {
		t.Fatalf("want 2 split-default steps, got %d", len(steps))
	}
	wantCIDR := []string{"0.0.0.0/1", "128.0.0.0/1"}
	for i, s := range steps {
		args := strings.Join(s.apply.args, " ")
		if s.apply.name != "route" || !strings.Contains(args, "add -net "+wantCIDR[i]) || !strings.Contains(args, "10.44.0.1") {
			t.Fatalf("step %d apply unexpected: %s %v", i, s.apply.name, s.apply.args)
		}
		undo := strings.Join(s.undo.args, " ")
		if s.undo.name != "route" || !strings.Contains(undo, "delete -net "+wantCIDR[i]) {
			t.Fatalf("step %d undo unexpected: %s %v", i, s.undo.name, s.undo.args)
		}
	}
}

func TestDarwinGatewayUnsupported(t *testing.T) {
	if _, err := buildRoutingSteps(RoleGateway, HostNetParams{TunName: "utun4"}); err == nil {
		t.Fatal("expected macOS gateway NAT to be reported unsupported")
	}
}
