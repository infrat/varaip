package vara

import (
	"errors"
	"log/slog"
	"time"
)

// PacketWriter is the sink for IP packets decoded from the radio link. The TUN
// device implements it.
type PacketWriter interface {
	WritePacket(pkt []byte) (int, error)
}

// Config configures a VARA FM client.
type Config struct {
	Host        string // VARA FM host, e.g. 127.0.0.1
	CmdPort     int    // command port; data port is CmdPort+1
	MyCall      string // our callsign
	Bandwidth   string // optional bandwidth command sent verbatim, e.g. "BW2300" for VARA HF; empty means do not send one (VARA FM)
	Compression bool   // enable VARA internal compression (default false)
	P2P         bool   // send "P2P SESSION" during handshake (experimental)
	HeaderComp  bool   // enable IPv4/TCP header compression over the data port

	// Exactly one of Listen / ConnectTo selects the operating mode.
	Listen    bool
	ConnectTo string // remote callsign to dial

	ConnectTimeout time.Duration // per-attempt CONNECT timeout
	ConnectRetries int           // number of CONNECT attempts before giving up
	ConnectBackoff time.Duration // delay between CONNECT attempts

	HighWM int // flow-control high watermark (bytes)
	LowWM  int // flow-control low watermark (bytes)

	MaxPayload int // maximum decoded frame payload (MTU + slack)

	ModemBackoff time.Duration // delay between modem reconnection attempts

	// OnFrame, if non-nil, receives each decoded framing-frame payload from the
	// data port instead of the default "decompress + write to PacketWriter"
	// path. PEP mode sets it to route mux messages; leave nil for the raw tunnel.
	OnFrame func(payload []byte)

	// OnSessionUp and OnSessionDown, if non-nil, are called when an ARQ session
	// becomes established and when it ends or is lost. PEP mode uses them to
	// reset per-session state and to tear down streams on session loss so no
	// local sender is left believing undelivered data crossed the air.
	OnSessionUp   func()
	OnSessionDown func()

	Logger *slog.Logger
}

func (c *Config) withDefaults() {
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if c.CmdPort == 0 {
		c.CmdPort = 8300
	}
	if c.ConnectTimeout == 0 {
		c.ConnectTimeout = 120 * time.Second
	}
	if c.ConnectRetries == 0 {
		c.ConnectRetries = 3
	}
	if c.ConnectBackoff == 0 {
		c.ConnectBackoff = 30 * time.Second
	}
	if c.MaxPayload == 0 {
		c.MaxPayload = 404
	}
	if c.HighWM == 0 {
		c.HighWM = 800
	}
	if c.LowWM == 0 {
		c.LowWM = 400
	}
	if c.ModemBackoff == 0 {
		c.ModemBackoff = 5 * time.Second
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

func (c *Config) validate() error {
	if c.MyCall == "" {
		return errors.New("mycall is required")
	}
	if c.Listen == (c.ConnectTo != "") {
		return errors.New("exactly one of listen or connect must be set")
	}
	return nil
}
