package pep

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"

	"varaip/internal/mux"
)

// streamCount reports the number of live streams the PEP is tracking.
func (p *PEP) streamCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.streams)
}

// deliverInbound drains the link into the peer's Inbound router (RAW-aware),
// preserving order. Unlike deliver it exercises the Phase 4 classifier path.
func (l *testLink) deliverInbound(ctx context.Context, peer *PEP) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-l.out:
			peer.Inbound(msg)
		}
	}
}

// teeWriter forwards packets to base and, when they are non-TCP IPv4 datagrams
// (the raw passthrough lane), also copies them to rec.
func teeWriter(base writerFunc, rec chan<- []byte) writerFunc {
	return func(pkt []byte) (int, error) {
		if rec != nil && len(pkt) >= 10 && pkt[0]>>4 == 4 && pkt[9] != 6 {
			select {
			case rec <- append([]byte(nil), pkt...):
			default:
			}
		}
		return base(pkt)
	}
}

// buildUDPv4 assembles a minimal IPv4/UDP datagram for the raw-lane test. It is
// never parsed by a real stack (the PEP passes it through verbatim), so header
// checksums are left zero.
func buildUDPv4(src, dst netip.Addr, payload []byte) []byte {
	total := 20 + 8 + len(payload)
	p := make([]byte, total)
	p[0] = 0x45 // version 4, IHL 5
	binary.BigEndian.PutUint16(p[2:4], uint16(total))
	p[8] = 64 // TTL
	p[9] = 17 // UDP
	copy(p[12:16], src.AsSlice())
	copy(p[16:20], dst.AsSlice())
	binary.BigEndian.PutUint16(p[20:22], 1234)                   // src port
	binary.BigEndian.PutUint16(p[22:24], 5678)                   // dst port
	binary.BigEndian.PutUint16(p[24:26], uint16(8+len(payload))) // UDP length
	copy(p[28:], payload)
	return p
}

// TestPEPMixedTCPAndRaw runs a TCP transfer through the terminator/re-originator
// and a concurrent non-TCP datagram through the raw passthrough lane over the
// same mux link, asserting both arrive intact — the Phase 4 mixed workload.
func TestPEPMixedTCPAndRaw(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const mtu = 1500
	westIP := netip.MustParseAddr("10.0.0.1")
	eastIP := netip.MustParseAddr("10.0.0.2")

	westHost := mustNetStack(t, westIP, mtu)
	eastHost := mustNetStack(t, eastIP, mtu)
	westLink := newTestLink()
	eastLink := newTestLink()

	eastRaw := make(chan []byte, 8)
	westTUN := teeWriter(injectWriter(westHost.inject), nil)
	eastTUN := teeWriter(injectWriter(eastHost.inject), eastRaw)

	westPEP := mustPEP(t, Options{PeerIP: eastIP, Odd: true, MTU: mtu, TUN: westTUN, Link: westLink})
	eastPEP := mustPEP(t, Options{PeerIP: westIP, Odd: false, MTU: mtu, TUN: eastTUN, Link: eastLink})

	// Host outbound packets go through the PEP classifier (Outbound); the air
	// delivers to the peer's RAW-aware Inbound router.
	go westHost.drainOutbound(ctx, injectWriter(westPEP.Outbound))
	go eastHost.drainOutbound(ctx, injectWriter(eastPEP.Outbound))
	go westLink.deliverInbound(ctx, eastPEP)
	go eastLink.deliverInbound(ctx, westPEP)
	go func() { _ = westPEP.Run(ctx) }()
	go func() { _ = eastPEP.Run(ctx) }()

	// TCP: echo a payload east<->west through the terminator.
	serverErr := make(chan error, 1)
	go runEchoServer(t, eastHost, eastIP, serverErr)
	payload := bytes.Repeat([]byte("mixed workload 0123456789 "), 60)
	got := dialAndEcho(ctx, t, westHost, eastIP, payload)
	if !bytes.Equal(got, payload) {
		t.Fatalf("tcp echo mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("echo server: %v", err)
	}

	// Raw lane: a UDP datagram must traverse the same link untouched.
	udp := buildUDPv4(westIP, eastIP, []byte("ping via raw lane"))
	westPEP.Outbound(udp)
	select {
	case rawPkt := <-eastRaw:
		if !bytes.Equal(rawPkt, udp) {
			t.Fatalf("raw datagram mismatch: got %d bytes, want %d", len(rawPkt), len(udp))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("raw datagram never reached the east TUN")
	}
	if westLink.count(mux.TypeRaw) == 0 {
		t.Fatal("west→east air carried no RAW message")
	}
	if westLink.count(mux.TypeOpen) != 1 {
		t.Fatalf("west→east OPEN count = %d, want 1", westLink.count(mux.TypeOpen))
	}
}

// TestPEPSessionResetAbortsStreams simulates a VARA session loss mid-stream: the
// PEP must move every live stream to CLOSED, abort the local net.Conn so the app
// observes a reset (not a silent stall), and restart with no leaked stream
// state.
func TestPEPSessionResetAbortsStreams(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	h := newHarness(t, ctx, 0)

	// An echo server on the east host so the stream fully establishes.
	serverErr := make(chan error, 1)
	go runEchoServer(t, h.eastHost, h.eastIP, serverErr)

	conn, err := gonet.DialContextTCP(ctx, h.westHost.stack, tcpip.FullAddress{
		NIC: nicID, Addr: tcpipAddr(h.eastIP), Port: 80,
	}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Exchange a byte so the west stream is registered and pumping both ways.
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	rbuf := make([]byte, 1)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(rbuf); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if h.westPEP.streamCount() == 0 {
		t.Fatal("expected a live stream before the session reset")
	}

	// Simulate the VARA session dropping on the west side.
	h.westPEP.ResetSession()

	if n := h.westPEP.streamCount(); n != 0 {
		t.Fatalf("streams after reset = %d, want 0 (leaked state)", n)
	}
	// The local app conn must now be reset rather than hang.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(rbuf); err == nil {
		t.Fatal("expected the local conn to be reset after session loss")
	}

	// A fresh session starts clean: the id allocator restarted at the first id
	// of the odd (caller) class, so no stale ids leak across the boundary.
	if id := h.westPEP.alloc.Next(); id != 1 {
		t.Fatalf("allocator next id after reset = %d, want 1", id)
	}
	_ = serverErr
}
