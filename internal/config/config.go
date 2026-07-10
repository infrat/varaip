// Package config parses varaip command-line flags with VARAIP_* environment
// variable fallbacks and validates the result.
package config

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// Config holds the fully-resolved daemon configuration.
type Config struct {
	VaraHost    string
	VaraPort    int
	MyCall      string
	Listen      bool
	Connect     string
	LocalIP     string
	PeerIP      string
	MTU         int
	BW          string
	Profile     string
	Mode        string
	Role        string
	WANIface    string
	Compression bool
	P2P         bool
	HeaderComp  bool
	HighWM      int
	LowWM       int
	TunName     string
	LogLevel    string
}

// defaultTunName returns the platform-appropriate default interface name.
func defaultTunName() string {
	if runtime.GOOS == "darwin" {
		// Empty/"utun" lets macOS pick the next free utun unit.
		return "utun"
	}
	return "vara0"
}

// Parse resolves configuration from args (excluding the program name) and the
// environment, then validates it.
func Parse(args []string) (*Config, error) {
	fs := flag.NewFlagSet("varaip", flag.ContinueOnError)
	c := &Config{}

	fs.StringVar(&c.VaraHost, "vara-host", envOr("VARAIP_VARA_HOST", "127.0.0.1"), "VARA FM host")
	fs.IntVar(&c.VaraPort, "vara-port", envInt("VARAIP_VARA_PORT", 8300), "VARA FM command port (data = port+1)")
	fs.StringVar(&c.MyCall, "mycall", envOr("VARAIP_MYCALL", ""), "our callsign (required)")
	fs.BoolVar(&c.Listen, "listen", envBool("VARAIP_LISTEN", false), "accept incoming ARQ connections")
	fs.StringVar(&c.Connect, "connect", envOr("VARAIP_CONNECT", ""), "remote callsign to dial (mutually exclusive with --listen)")
	fs.StringVar(&c.LocalIP, "local-ip", envOr("VARAIP_LOCAL_IP", ""), "point-to-point local address")
	fs.StringVar(&c.PeerIP, "peer-ip", envOr("VARAIP_PEER_IP", ""), "point-to-point peer address")
	fs.IntVar(&c.MTU, "mtu", envInt("VARAIP_MTU", 400), "interface MTU (128-1500)")
	fs.StringVar(&c.BW, "bw", envOr("VARAIP_BW", ""), "VARA HF bandwidth command, e.g. BW2300 (empty = do not send; VARA FM sets mode in its GUI)")
	fs.StringVar(&c.Profile, "profile", envOr("VARAIP_PROFILE", ""), "tuning profile: interactive (low latency) or bulk (high throughput); sets MTU and watermarks unless overridden")
	fs.StringVar(&c.Mode, "mode", envOr("VARAIP_MODE", "pep"), "datapath mode: pep (transparent TCP proxy) or tunnel (raw IP passthrough)")
	fs.StringVar(&c.Role, "role", envOr("VARAIP_ROLE", "peer"), "gateway role: peer (point-to-point, default), gateway (share this station's internet) or client (route all traffic through the peer gateway)")
	fs.StringVar(&c.WANIface, "wan-iface", envOr("VARAIP_WAN_IFACE", ""), "gateway WAN interface for NAT (empty = auto-detect from the default route)")
	fs.BoolVar(&c.Compression, "compression", envBool("VARAIP_COMPRESSION", false), "enable VARA's built-in data compression")
	fs.BoolVar(&c.P2P, "p2p", envBool("VARAIP_P2P", false), "request a VARA P2P SESSION during handshake (experimental)")
	fs.BoolVar(&c.HeaderComp, "header-compress", envBool("VARAIP_HEADER_COMPRESS", false), "enable RFC 1144-style IPv4/TCP header compression over the data port")
	fs.IntVar(&c.HighWM, "high-wm", envInt("VARAIP_HIGH_WM", 0), "flow-control high watermark in bytes (default 2*MTU)")
	fs.IntVar(&c.LowWM, "low-wm", envInt("VARAIP_LOW_WM", 0), "flow-control low watermark in bytes (default 1*MTU)")
	fs.StringVar(&c.TunName, "tun-name", envOr("VARAIP_TUN_NAME", defaultTunName()), "requested interface name")
	fs.StringVar(&c.LogLevel, "log-level", envOr("VARAIP_LOG_LEVEL", "info"), "log level: debug, info, warn, error")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	c.BW = normalizeBW(c.BW)
	c.Mode = strings.ToLower(strings.TrimSpace(c.Mode))
	c.Role = strings.ToLower(strings.TrimSpace(c.Role))

	if err := c.applyProfile(setFlags(fs)); err != nil {
		return nil, err
	}

	if c.HighWM == 0 {
		c.HighWM = 2 * c.MTU
	}
	if c.LowWM == 0 {
		c.LowWM = c.MTU
	}

	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) validate() error {
	if c.MyCall == "" {
		return fmt.Errorf("--mycall is required")
	}
	if c.Listen == (c.Connect != "") {
		return fmt.Errorf("exactly one of --listen or --connect must be set")
	}
	if c.MTU < 128 || c.MTU > 1500 {
		return fmt.Errorf("--mtu must be between 128 and 1500")
	}
	if (c.LocalIP == "") != (c.PeerIP == "") {
		return fmt.Errorf("--local-ip and --peer-ip must be set together")
	}
	if c.LowWM > c.HighWM {
		return fmt.Errorf("--low-wm must not exceed --high-wm")
	}
	if c.Mode != "pep" && c.Mode != "tunnel" {
		return fmt.Errorf("--mode must be \"pep\" or \"tunnel\"")
	}
	if c.Mode == "pep" && c.PeerIP == "" {
		return fmt.Errorf("--peer-ip is required in pep mode (the netstack owns the peer address)")
	}
	if err := c.validateRole(); err != nil {
		return err
	}
	return nil
}

// validateRole checks the gateway role and its prerequisites. The gateway and
// client roles require pep mode (they build on the transparent proxy and stream
// layer) and point-to-point addressing (the client routes everything through
// the peer, the gateway sources NAT from the link).
func (c *Config) validateRole() error {
	switch c.Role {
	case "peer":
		return nil
	case "gateway", "client":
		if c.Mode != "pep" {
			return fmt.Errorf("--role %s requires --mode pep", c.Role)
		}
		if c.LocalIP == "" || c.PeerIP == "" {
			return fmt.Errorf("--role %s requires --local-ip and --peer-ip", c.Role)
		}
		return nil
	default:
		return fmt.Errorf("--role must be \"peer\", \"gateway\" or \"client\"")
	}
}

// setFlags returns the set of flag names that were explicitly provided on the
// command line, so profile defaults do not clobber user overrides.
func setFlags(fs *flag.FlagSet) map[string]bool {
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

// applyProfile fills MTU and watermark defaults from the named profile, leaving
// any value the user set explicitly untouched. An unknown profile is an error.
func (c *Config) applyProfile(set map[string]bool) error {
	var mtu, high, low int
	switch c.Profile {
	case "":
		return nil
	case "interactive":
		mtu, high, low = 256, 512, 256
	case "bulk":
		mtu, high, low = 1500, 12000, 6000
	default:
		return fmt.Errorf("--profile must be \"interactive\" or \"bulk\"")
	}
	if !set["mtu"] {
		c.MTU = mtu
	}
	if !set["high-wm"] {
		c.HighWM = high
	}
	if !set["low-wm"] {
		c.LowWM = low
	}
	return nil
}

// normalizeBW canonicalizes a VARA HF bandwidth flag. An empty value is left
// empty (no BW command is sent, which is correct for VARA FM). Otherwise the
// value is upper-cased and a "BW" prefix is added if missing, so both
// "2300" and "BW2300" yield "BW2300".
func normalizeBW(v string) string {
	v = strings.ToUpper(strings.TrimSpace(v))
	if v == "" {
		return ""
	}
	if !strings.HasPrefix(v, "BW") {
		v = "BW" + v
	}
	return v
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b
		}
	}
	return def
}
