package vara_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"varaip/internal/vara"
	"varaip/test/fakevara"
)

// recvPacket waits for the next packet delivered to a capture, failing the test
// on timeout.
func recvPacket(t *testing.T, c *capture, dir string) []byte {
	t.Helper()
	select {
	case p := <-c.ch:
		return p
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: no packet delivered before timeout", dir)
		return nil
	}
}

// TestTwoStationBridgeEndToEnd wires two varaip stations through a pair of
// linked fake VARA FM modems and verifies that IP-style packets flow both ways
// across the complete path: SendPacket -> framing.Encode -> data port ->
// (bridged modems) -> peer data port -> inbound pump -> framing decode ->
// PacketWriter. This is the closest we get to two live daemons without a real
// radio or a kernel TUN device.
func TestTwoStationBridgeEndToEnd(t *testing.T) {
	const callA, callB = "SP9AAA", "SP9BBB"

	// Modem A serves the listening station and simulates an incoming call from
	// B once station A issues LISTEN ON. Modem B serves the dialing station.
	// Linking them bridges the two data ports so each side's frames reach the
	// other, exactly like an over-the-air ARQ session.
	modemA, err := fakevara.Start(fakevara.Options{
		ConnectDelay:     10 * time.Millisecond,
		AutoIncomingCall: callB,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer modemA.Close()

	modemB, err := fakevara.Start(fakevara.Options{
		ConnectDelay: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer modemB.Close()

	fakevara.Link(modemA, modemB)

	capA := newCapture()
	cfgA := baseConfig(modemA)
	cfgA.MyCall = callA
	cfgA.Listen = true
	stationA, err := vara.New(cfgA, capA)
	if err != nil {
		t.Fatal(err)
	}

	capB := newCapture()
	cfgB := baseConfig(modemB)
	cfgB.MyCall = callB
	cfgB.ConnectTo = callA
	stationB, err := vara.New(cfgB, capB)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go stationA.Run(ctx)
	go stationB.Run(ctx)

	waitConnected(t, stationA)
	waitConnected(t, stationB)

	// B -> A: a single "IP packet" (arbitrary distinctive payload).
	pktBA := []byte{0x45, 0x00, 0x00, 0x1c, 0xb1, 0x00, 0x00, 0x40, 0x01, 0xde, 0xad}
	stationB.SendPacket(pktBA)
	if got := recvPacket(t, capA, "B->A"); !bytes.Equal(got, pktBA) {
		t.Fatalf("B->A mismatch: got %x want %x", got, pktBA)
	}

	// A -> B: reply in the other direction.
	pktAB := []byte{0x45, 0x00, 0x00, 0x1c, 0xa2, 0x00, 0x00, 0x40, 0x01, 0xbe, 0xef}
	stationA.SendPacket(pktAB)
	if got := recvPacket(t, capB, "A->B"); !bytes.Equal(got, pktAB) {
		t.Fatalf("A->B mismatch: got %x want %x", got, pktAB)
	}

	// Burst of many back-to-back packets B -> A to exercise framing across
	// arbitrary TCP chunk boundaries and confirm ordering is preserved.
	const burst = 64
	for i := 0; i < burst; i++ {
		stationB.SendPacket([]byte{0x45, 0x00, byte(i >> 8), byte(i), 0x99})
	}
	for i := 0; i < burst; i++ {
		got := recvPacket(t, capA, "B->A burst")
		want := []byte{0x45, 0x00, byte(i >> 8), byte(i), 0x99}
		if !bytes.Equal(got, want) {
			t.Fatalf("burst packet %d out of order/corrupt: got %x want %x", i, got, want)
		}
	}
}
