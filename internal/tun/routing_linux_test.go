//go:build linux

package tun

import (
	"strings"
	"testing"
)

func TestParseDefaultIface(t *testing.T) {
	cases := map[string]string{
		"default via 192.168.1.1 dev eth0 proto dhcp metric 100":  "eth0",
		"default via 10.0.0.1 dev wlan0 proto static":             "wlan0",
		"default via 192.168.0.1 dev enp3s0\nsomething else dev x": "enp3s0",
	}
	for out, want := range cases {
		got, err := parseDefaultIface(out)
		if err != nil {
			t.Fatalf("parseDefaultIface(%q): %v", out, err)
		}
		if got != want {
			t.Fatalf("parseDefaultIface(%q) = %q, want %q", out, got, want)
		}
	}
}

func TestParseDefaultIfaceNoDefault(t *testing.T) {
	if _, err := parseDefaultIface(""); err == nil {
		t.Fatal("expected error for empty route output")
	}
	if _, err := parseDefaultIface("blackhole default\n"); err == nil {
		t.Fatal("expected error when no dev field is present")
	}
}

func TestLinuxClientSteps(t *testing.T) {
	steps := linuxClientSteps(HostNetParams{TunName: "vara0", PeerIP: "10.44.0.1"})
	if len(steps) != 2 {
		t.Fatalf("want 2 split-default steps, got %d", len(steps))
	}
	for i, s := range steps {
		if s.apply.name != "ip" || s.apply.args[0] != "route" || s.apply.args[1] != "add" {
			t.Fatalf("step %d apply unexpected: %v", i, s.apply.args)
		}
		if s.undo.name != "ip" || s.undo.args[1] != "del" {
			t.Fatalf("step %d undo unexpected: %v", i, s.undo.args)
		}
		if !strings.Contains(strings.Join(s.apply.args, " "), "via 10.44.0.1 dev vara0") {
			t.Fatalf("step %d missing via/dev: %v", i, s.apply.args)
		}
	}
}
