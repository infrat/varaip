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
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"varaip/internal/config"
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

	if err := run(cfg, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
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

	client, err := vara.New(varaConfig(cfg, log), dev)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Run(ctx) }()
	go tunReader(ctx, dev, client, log)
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
