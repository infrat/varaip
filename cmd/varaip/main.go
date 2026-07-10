// Command varaip tunnels IP packets over a VARA FM ARQ session, exposing a
// virtual network interface (TUN/utun/Wintun) for TCP/IP connectivity between
// two amateur-radio stations.
//
// IMPORTANT: Amateur-radio regulations prohibit encrypted content on ham bands.
// Run only plaintext protocols over this link. Do not add encryption.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"varaip/internal/config"
	"varaip/internal/pep"
	"varaip/internal/tun"
	"varaip/internal/vara"
)

// version is the build version, overridden at release time via
// -ldflags "-X main.version=<tag>". Defaults to "dev" for local builds.
var version = "dev"

func main() {
	cfg, err := config.Parse(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "varaip:", err)
		os.Exit(2)
	}

	log := newLogger(cfg.LogLevel)
	log.Info("varaip starting", "version", version)
	warnGatewayRole(cfg, log)

	if err := run(cfg, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// warnGatewayRole emits the mandatory legal reminder when running as an internet
// gateway or client. Amateur-radio rules prohibit transmitting encrypted content
// to obscure meaning; varaip does not filter traffic, so passing (for example)
// HTTPS is the operator's legal responsibility. See docs/gateway-mode.md.
func warnGatewayRole(cfg *config.Config, log *slog.Logger) {
	switch cfg.Role {
	case "gateway":
		log.Warn("running as INTERNET GATEWAY: you are responsible for what you transmit; " +
			"amateur-radio rules prohibit encrypted content (e.g. HTTPS/TLS) to obscure meaning — " +
			"prefer plaintext services. varaip logs but does not block traffic.")
	case "client":
		log.Warn("running as GATEWAY CLIENT: all traffic is routed over the RF link; " +
			"amateur-radio rules prohibit encrypted content (e.g. HTTPS/TLS) to obscure meaning — " +
			"prefer plaintext services.")
	}
}

func run(cfg *config.Config, log *slog.Logger) error {
	dev, err := tun.Create(cfg.TunName, cfg.MTU)
	if err != nil {
		return withPrivilegeHint(fmt.Errorf("create TUN interface: %w", err))
	}
	defer dev.Close()
	log.Info("interface up", "name", dev.Name(), "mtu", dev.MTU())

	if cfg.LocalIP != "" {
		if err := tun.Configure(dev.Name(), cfg.LocalIP, cfg.PeerIP, cfg.MTU); err != nil {
			return fmt.Errorf("configure interface: %w", err)
		}
		log.Info("addressed interface", "local", cfg.LocalIP, "peer", cfg.PeerIP)
	} else {
		log.Info("no addresses given; configure the interface manually", "name", dev.Name())
	}

	// Install role-specific host routing/NAT (client default route, gateway
	// forwarding + NAT). No-op for the default peer role. Reverted on shutdown.
	netCleanup, err := tun.ConfigureHostNetwork(tunRole(cfg.Role), tun.HostNetParams{
		TunName:  dev.Name(),
		LocalIP:  cfg.LocalIP,
		PeerIP:   cfg.PeerIP,
		WANIface: cfg.WANIface,
		Logger:   log,
	})
	if err != nil {
		return fmt.Errorf("configure host networking: %w", err)
	}
	defer netCleanup()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	proxy, link, err := setupPEP(ctx, cfg, dev, log)
	if err != nil {
		return err
	}
	if proxy != nil {
		defer proxy.Close()
	}

	vc := varaConfig(cfg, log)
	if proxy != nil {
		vc.OnFrame = proxy.Inbound
		// Reset per-session mux state on session boundaries, and abort all
		// streams on session loss so no sender believes undelivered data
		// crossed the air.
		vc.OnSessionUp = proxy.ResetSession
		vc.OnSessionDown = proxy.ResetSession
	}
	client, err := vara.New(vc, dev)
	if err != nil {
		return err
	}
	if link != nil {
		link.client = client
	}

	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Run(ctx) }()
	if proxy != nil {
		go func() { _ = proxy.Run(ctx) }()
		go tunReaderPEP(ctx, dev, proxy, log)
		log.Info("datapath mode", "mode", "pep", "peer", cfg.PeerIP)
	} else {
		go tunReader(ctx, dev, client, log)
		log.Info("datapath mode", "mode", "tunnel")
	}
	go statsLoop(ctx, client, log)

	<-ctx.Done()
	log.Info("signal received; shutting down")
	select {
	case <-clientDone:
	case <-time.After(8 * time.Second):
		log.Warn("modem client did not stop in time")
	}
	return nil
}

// muxLink adapts the VARA client to pep.MuxWriter: it gates on flow control so
// the aggregate BUFFER watermark throttles the mux lane just as it throttles
// the raw tunnel, then frames the mux message onto the data port.
type muxLink struct {
	ctx    context.Context
	client *vara.Client
}

func (l *muxLink) WriteMux(msg []byte) error {
	if err := l.client.WaitSendable(l.ctx); err != nil {
		return err
	}
	return l.client.SendFrame(msg)
}

// tunRole maps the validated config role string onto the tun.Role enum for
// host routing/NAT setup.
func tunRole(role string) tun.Role {
	switch role {
	case "gateway":
		return tun.RoleGateway
	case "client":
		return tun.RoleClient
	default:
		return tun.RolePeer
	}
}

// pepRole maps the validated config role string onto the pep.Role enum. The
// config layer has already rejected any other value.
func pepRole(role string) pep.Role {
	switch role {
	case "gateway":
		return pep.RoleGateway
	case "client":
		return pep.RoleClient
	default:
		return pep.RolePeer
	}
}

// setupPEP builds the transparent proxy when running in pep mode. It returns
// (nil, nil, nil) in tunnel mode. The returned link's client field must be set
// by the caller once the VARA client exists (they reference each other).
func setupPEP(ctx context.Context, cfg *config.Config, dev tun.Device, log *slog.Logger) (*pep.PEP, *muxLink, error) {
	if cfg.Mode != "pep" {
		return nil, nil, nil
	}
	peerAddr, err := netip.ParseAddr(cfg.PeerIP)
	if err != nil || !peerAddr.Is4() {
		return nil, nil, fmt.Errorf("pep mode requires an IPv4 --peer-ip, got %q", cfg.PeerIP)
	}
	link := &muxLink{ctx: ctx}
	proxy, err := pep.New(pep.Options{
		Role:          pepRole(cfg.Role),
		PeerIP:        peerAddr,
		Odd:           cfg.Connect != "", // caller side uses odd stream ids
		MTU:           cfg.MTU,
		InitialCredit: cfg.HighWM,
		TUN:           dev,
		Link:          link,
		Logger:        log,
	})
	if err != nil {
		return nil, nil, err
	}
	return proxy, link, nil
}

// tunReader pumps packets from the TUN device to the radio link, applying
// flow-control backpressure before each read. Packets read while disconnected
// are dropped inside SendPacket.
func tunReader(ctx context.Context, dev tun.Device, client *vara.Client, log *slog.Logger) {
	buf := make([]byte, 65535)
	for {
		if err := client.WaitSendable(ctx); err != nil {
			return
		}
		n, err := dev.ReadPacket(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Error("tun read failed", "err", err)
			return
		}
		if n == 0 {
			continue
		}
		client.SendPacket(buf[:n])
	}
}

// tunReaderPEP pumps packets from the TUN device through the PEP classifier:
// TCP segments are terminated in the userspace netstack and everything else
// takes the raw passthrough lane. Flow-control backpressure is applied inside
// the mux link (raw lane) and the per-stream credit windows (TCP), so unlike
// tunReader it does not gate before each read.
func tunReaderPEP(ctx context.Context, dev tun.Device, proxy *pep.PEP, log *slog.Logger) {
	buf := make([]byte, 65535)
	for {
		n, err := dev.ReadPacket(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Error("tun read failed", "err", err)
			return
		}
		if n == 0 {
			continue
		}
		proxy.Outbound(buf[:n])
		if ctx.Err() != nil {
			return
		}
	}
}

// statsLoop logs traffic counters every 60 seconds.
func statsLoop(ctx context.Context, client *vara.Client, log *slog.Logger) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s := client.Stats()
			log.Info("counters",
				"connected", s.Connected,
				"pkts_in", s.PacketsIn, "bytes_in", s.BytesIn,
				"pkts_out", s.PacketsOut, "bytes_out", s.BytesOut,
				"drop_notconn", s.DropNotConnected,
				"drop_crc", s.DropCRC, "drop_oversize", s.DropOversize,
				"buffer", s.Buffer)
		}
	}
}

func varaConfig(cfg *config.Config, log *slog.Logger) vara.Config {
	return vara.Config{
		Host:        cfg.VaraHost,
		CmdPort:     cfg.VaraPort,
		MyCall:      strings.ToUpper(cfg.MyCall),
		Bandwidth:   cfg.BW,
		Compression: cfg.Compression,
		P2P:         cfg.P2P,
		HeaderComp:  cfg.HeaderComp,
		Listen:      cfg.Listen,
		ConnectTo:   strings.ToUpper(cfg.Connect),
		HighWM:      cfg.HighWM,
		LowWM:       cfg.LowWM,
		MaxPayload:  cfg.MTU + 8,
		Logger:      log,
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

// withPrivilegeHint augments TUN creation errors with an actionable hint when
// the process likely lacks the required privileges.
func withPrivilegeHint(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrPermission) || isPrivilegeError(err) {
		return fmt.Errorf("%w\nhint: creating a TUN interface requires elevated privileges (run as root/Administrator)", err)
	}
	return err
}

func isPrivilegeError(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "permission denied") ||
		strings.Contains(s, "operation not permitted") ||
		strings.Contains(s, "access is denied")
}
