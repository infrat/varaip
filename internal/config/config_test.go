package config

import "testing"

func TestParseConnectMode(t *testing.T) {
	c, err := Parse([]string{"--mycall", "SP9ABC", "--connect", "SP9XYZ",
		"--local-ip", "10.44.0.2", "--peer-ip", "10.44.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if c.MyCall != "SP9ABC" || c.Connect != "SP9XYZ" {
		t.Fatalf("unexpected callsigns: %+v", c)
	}
	if c.HighWM != 2*c.MTU || c.LowWM != c.MTU {
		t.Fatalf("watermark defaults not derived from MTU: %+v", c)
	}
}

func TestParseRequiresMycall(t *testing.T) {
	if _, err := Parse([]string{"--listen"}); err == nil {
		t.Fatal("expected error when --mycall is missing")
	}
}

func TestParseListenAndConnectMutuallyExclusive(t *testing.T) {
	_, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--connect", "SP9XYZ"})
	if err == nil {
		t.Fatal("expected error when both --listen and --connect are set")
	}
	_, err = Parse([]string{"--mycall", "SP9ABC"})
	if err == nil {
		t.Fatal("expected error when neither --listen nor --connect is set")
	}
}

func TestParseRejectsBadValues(t *testing.T) {
	cases := [][]string{
		{"--mycall", "SP9ABC", "--listen", "--mtu", "99"},
		{"--mycall", "SP9ABC", "--listen", "--mtu", "2000"},
		{"--mycall", "SP9ABC", "--listen", "--local-ip", "10.0.0.1"}, // peer missing
	}
	for _, args := range cases {
		if _, err := Parse(args); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}

func TestParseEnvFallback(t *testing.T) {
	t.Setenv("VARAIP_MYCALL", "SP9ENV")
	t.Setenv("VARAIP_VARA_PORT", "9000")
	c, err := Parse([]string{"--listen", "--mode", "tunnel"})
	if err != nil {
		t.Fatal(err)
	}
	if c.MyCall != "SP9ENV" {
		t.Fatalf("env MYCALL not applied: %q", c.MyCall)
	}
	if c.VaraPort != 9000 {
		t.Fatalf("env VARA_PORT not applied: %d", c.VaraPort)
	}
}

func TestParseNormalizesBW(t *testing.T) {
	cases := map[string]string{
		"":       "",       // VARA FM: no BW command
		"2300":   "BW2300", // bare number gets BW prefix
		"bw2300": "BW2300", // lower-case normalized
		"BW500":  "BW500",  // already canonical
		" 2750 ": "BW2750", // trimmed
	}
	for in, want := range cases {
		c, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--mode", "tunnel", "--bw", in})
		if err != nil {
			t.Fatalf("Parse(--bw %q) error: %v", in, err)
		}
		if c.BW != want {
			t.Fatalf("normalizeBW(%q) = %q, want %q", in, c.BW, want)
		}
	}
}

func TestParseFeatureFlags(t *testing.T) {
	c, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--mode", "tunnel",
		"--compression", "--p2p", "--header-compress"})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Compression || !c.P2P || !c.HeaderComp {
		t.Fatalf("feature flags not set: %+v", c)
	}
}

func TestParseProfileInteractive(t *testing.T) {
	c, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--mode", "tunnel", "--profile", "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if c.MTU != 256 || c.HighWM != 512 || c.LowWM != 256 {
		t.Fatalf("interactive profile defaults wrong: %+v", c)
	}
}

func TestParseProfileBulk(t *testing.T) {
	c, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--mode", "tunnel", "--profile", "bulk"})
	if err != nil {
		t.Fatal(err)
	}
	if c.MTU != 1500 || c.HighWM != 12000 || c.LowWM != 6000 {
		t.Fatalf("bulk profile defaults wrong: %+v", c)
	}
}

func TestParseProfileRespectsExplicitOverrides(t *testing.T) {
	c, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--mode", "tunnel",
		"--profile", "bulk", "--mtu", "400", "--high-wm", "8000"})
	if err != nil {
		t.Fatal(err)
	}
	if c.MTU != 400 {
		t.Fatalf("explicit --mtu should override profile, got %d", c.MTU)
	}
	if c.HighWM != 8000 {
		t.Fatalf("explicit --high-wm should override profile, got %d", c.HighWM)
	}
	if c.LowWM != 6000 {
		t.Fatalf("unset --low-wm should take profile default, got %d", c.LowWM)
	}
}

func TestParseRejectsUnknownProfile(t *testing.T) {
	if _, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--profile", "turbo"}); err == nil {
		t.Fatal("expected error for unknown profile")
	}
}

func TestParseModeDefaultsToPEP(t *testing.T) {
	c, err := Parse([]string{"--mycall", "SP9ABC", "--listen",
		"--local-ip", "10.44.0.2", "--peer-ip", "10.44.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != "pep" {
		t.Fatalf("default mode = %q, want pep", c.Mode)
	}
}

func TestParsePEPRequiresPeerIP(t *testing.T) {
	if _, err := Parse([]string{"--mycall", "SP9ABC", "--listen"}); err == nil {
		t.Fatal("expected error: pep mode requires --peer-ip")
	}
}

func TestParseRejectsUnknownMode(t *testing.T) {
	if _, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--mode", "turbo"}); err == nil {
		t.Fatal("expected error for unknown mode")
	}
}

func TestParseRoleDefaultsToPeer(t *testing.T) {
	c, err := Parse([]string{"--mycall", "SP9ABC", "--listen",
		"--local-ip", "10.44.0.1", "--peer-ip", "10.44.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Role != "peer" {
		t.Fatalf("default role = %q, want peer", c.Role)
	}
}

func TestParseGatewayAndClientRoles(t *testing.T) {
	for _, role := range []string{"gateway", "client"} {
		c, err := Parse([]string{"--mycall", "SP9ABC", "--listen",
			"--local-ip", "10.44.0.1", "--peer-ip", "10.44.0.2", "--role", role})
		if err != nil {
			t.Fatalf("Parse(--role %s) error: %v", role, err)
		}
		if c.Role != role {
			t.Fatalf("role = %q, want %q", c.Role, role)
		}
	}
}

func TestParseRoleRequiresPEPMode(t *testing.T) {
	_, err := Parse([]string{"--mycall", "SP9ABC", "--listen", "--mode", "tunnel",
		"--local-ip", "10.44.0.1", "--peer-ip", "10.44.0.2", "--role", "gateway"})
	if err == nil {
		t.Fatal("expected error: gateway role requires pep mode")
	}
}

func TestParseRoleRequiresAddressing(t *testing.T) {
	// pep mode already requires --peer-ip; the gateway/client roles additionally
	// require --local-ip so the point-to-point link is fully addressed.
	_, err := Parse([]string{"--mycall", "SP9ABC", "--listen",
		"--peer-ip", "10.44.0.2", "--role", "client"})
	if err == nil {
		t.Fatal("expected error: client role requires --local-ip and --peer-ip")
	}
}

func TestParseRejectsUnknownRole(t *testing.T) {
	_, err := Parse([]string{"--mycall", "SP9ABC", "--listen",
		"--local-ip", "10.44.0.1", "--peer-ip", "10.44.0.2", "--role", "router"})
	if err == nil {
		t.Fatal("expected error for unknown role")
	}
}

func TestParseRoleEnvFallback(t *testing.T) {
	t.Setenv("VARAIP_ROLE", "gateway")
	c, err := Parse([]string{"--mycall", "SP9ABC", "--listen",
		"--local-ip", "10.44.0.1", "--peer-ip", "10.44.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Role != "gateway" {
		t.Fatalf("env ROLE not applied: %q", c.Role)
	}
}
