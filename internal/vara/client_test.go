package vara_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"varaip/internal/vara"
	"varaip/test/fakevara"
)

// capture is a vara.PacketWriter that records delivered packets.
type capture struct {
	mu   sync.Mutex
	pkts [][]byte
	ch   chan []byte
}

func newCapture() *capture {
	return &capture{ch: make(chan []byte, 1024)}
}

func (c *capture) WritePacket(p []byte) (int, error) {
	cp := append([]byte(nil), p...)
	c.mu.Lock()
	c.pkts = append(c.pkts, cp)
	c.mu.Unlock()
	select {
	case c.ch <- cp:
	default:
	}
	return len(p), nil
}

func waitConnected(t *testing.T, c *vara.Client) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c.Stats().Connected {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("client did not reach connected state")
}

func baseConfig(m *fakevara.Modem) vara.Config {
	return vara.Config{
		Host:           m.Host(),
		CmdPort:        m.CmdPort(),
		MyCall:         "SP9ABC",
		ConnectTimeout: 2 * time.Second,
		ConnectBackoff: 100 * time.Millisecond,
		MaxPayload:     1500,
	}
}

func TestConnectModeRoundTrip(t *testing.T) {
	m, err := fakevara.Start(fakevara.Options{ConnectDelay: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	cap := newCapture()
	cfg := baseConfig(m)
	cfg.ConnectTo = "SP9XYZ"
	client, err := vara.New(cfg, cap)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(ctx)

	waitConnected(t, client)

	want := []byte{0x45, 0x00, 0x00, 0x1c, 0xde, 0xad, 0xbe, 0xef}
	client.SendPacket(want)

	select {
	case got := <-cap.ch:
		if string(got) != string(want) {
			t.Fatalf("round-trip mismatch: got %x want %x", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("packet did not round-trip through the modem")
	}
}

func TestListenModeIncomingCall(t *testing.T) {
	m, err := fakevara.Start(fakevara.Options{
		ConnectDelay:     10 * time.Millisecond,
		AutoIncomingCall: "SP9XYZ",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	cfg := baseConfig(m)
	cfg.Listen = true
	client, err := vara.New(cfg, newCapture())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(ctx)

	waitConnected(t, client)
}

func TestGracefulShutdown(t *testing.T) {
	m, err := fakevara.Start(fakevara.Options{ConnectDelay: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	cfg := baseConfig(m)
	cfg.ConnectTo = "SP9XYZ"
	client, err := vara.New(cfg, newCapture())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()

	waitConnected(t, client)
	cancel()

	select {
	case err := <-runDone:
		if err != context.Canceled {
			t.Fatalf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
}

func TestFlowControlBoundsBuffer(t *testing.T) {
	// A slow modem (2000 B/s) must not accumulate an unbounded queue: flow
	// control should keep BUFFER near the high watermark.
	m, err := fakevara.Start(fakevara.Options{
		ConnectDelay:    10 * time.Millisecond,
		RateBytesPerSec: 2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	cfg := baseConfig(m)
	cfg.ConnectTo = "SP9XYZ"
	cfg.HighWM = 800
	cfg.LowWM = 400
	client, err := vara.New(cfg, newCapture())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(ctx)
	waitConnected(t, client)

	pkt := make([]byte, 400)
	pkt[0] = 0x45
	sendCtx, sendCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer sendCancel()

	// Sender applies flow-control backpressure exactly like the daemon's TUN
	// reader loop.
	go func() {
		for {
			if err := client.WaitSendable(sendCtx); err != nil {
				return
			}
			client.SendPacket(pkt)
		}
	}()

	var maxBuffer int64
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if b := client.Stats().Buffer; b > maxBuffer {
			maxBuffer = b
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Without flow control a 1.5s burst at ~one packet per loop would queue
	// tens of KB. With it, the queue must stay bounded near the watermark.
	if maxBuffer > 5000 {
		t.Fatalf("flow control failed to bound queue: max BUFFER = %d", maxBuffer)
	}
	if maxBuffer == 0 {
		t.Fatalf("expected some queue build-up to exercise flow control")
	}
}
