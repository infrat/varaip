// Command fakevara runs a standalone fake VARA FM modem for manual testing. It
// answers the command/data ports and loops data back to the client (or, with
// two instances, you can bridge them in code). Never use with real radios.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"varaip/test/fakevara"
)

func main() {
	host := flag.String("host", "127.0.0.1", "host to bind")
	port := flag.Int("port", 8300, "command port (data = port+1)")
	bw := flag.Int("bw", 2400, "reported bandwidth")
	rate := flag.Int("rate", 0, "transmit rate in bytes/sec (0 = unlimited)")
	incoming := flag.String("incoming", "", "simulate an incoming call from this callsign on LISTEN ON")
	connectDelay := flag.Duration("connect-delay", 500*time.Millisecond, "delay before CONNECTED")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	m, err := fakevara.StartAt(*host, *port, fakevara.Options{
		BW:               *bw,
		RateBytesPerSec:  *rate,
		ConnectDelay:     *connectDelay,
		AutoIncomingCall: *incoming,
		Logger:           log,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakevara:", err)
		os.Exit(1)
	}
	defer m.Close()
	log.Info("fake VARA FM modem listening", "cmd", *port, "data", *port+1)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	log.Info("shutting down")
}
