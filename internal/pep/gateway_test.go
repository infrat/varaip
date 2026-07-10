package pep

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"varaip/internal/mux"
)

// nopWriter discards outbound packets; the gateway-role test exercises only the
// stream (mux) path, not the netstack raw lane.
type nopWriter struct{}

func (nopWriter) WritePacket(pkt []byte) (int, error) { return len(pkt), nil }

// TestGatewayReoriginatesToOSSocket verifies the gateway role: on receiving an
// OPEN, the PEP dials the real destination through the host OS network stack
// (not the userspace netstack) and pumps bytes both ways. A local TCP echo
// listener stands in for "the internet". This is the core of internet-gateway
// mode — the client's traffic egresses via an ordinary OS socket.
func TestGatewayReoriginatesToOSSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// A real OS TCP listener acting as the internet destination, echoing bytes.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn) // echo until the client half-closes
	}()

	dst := ln.Addr().(*net.TCPAddr)
	dstAddr := netip.MustParseAddr("127.0.0.1")

	// The gateway PEP. PeerIP is only used for point-to-point addressing here;
	// the re-originator dials the OS socket regardless.
	link := newTestLink()
	gw := mustPEP(t, Options{
		Role:   RoleGateway,
		PeerIP: netip.MustParseAddr("10.44.0.2"),
		Odd:    false,
		MTU:    1500,
		TUN:    nopWriter{},
		Link:   link,
	})
	go func() { _ = gw.Run(ctx) }()

	// Drive the gateway as if the client opened stream 1 to the destination.
	const sid = 1
	var dst4 [4]byte
	copy(dst4[:], dstAddr.AsSlice())
	gw.HandleMux(mux.Open(sid, dst4, uint16(dst.Port), 40000))

	payload := bytes.Repeat([]byte("gateway egress via OS socket 0123456789 "), 30)
	gw.HandleMux(mux.Data(sid, payload))
	gw.HandleMux(mux.Close(sid)) // half-close so the echo server returns EOF

	// Collect DATA echoed back on the link until the stream closes.
	got := collectStreamData(ctx, t, link, sid, len(payload))
	if !bytes.Equal(got, payload) {
		t.Fatalf("gateway echo mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	if link.count(mux.TypeReset) != 0 {
		t.Fatalf("unexpected RESET: dial to a live listener should succeed")
	}
}

// TestGatewayDialRefusedResets verifies the gateway emits a RESET when the
// re-originated OS dial is refused (nothing listening on the target port).
func TestGatewayDialRefusedResets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Bind then immediately close a listener to obtain a port nothing listens on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	link := newTestLink()
	gw := mustPEP(t, Options{
		Role:   RoleGateway,
		PeerIP: netip.MustParseAddr("10.44.0.2"),
		MTU:    1500,
		TUN:    nopWriter{},
		Link:   link,
	})
	go func() { _ = gw.Run(ctx) }()

	var dst4 [4]byte
	copy(dst4[:], netip.MustParseAddr("127.0.0.1").AsSlice())
	gw.HandleMux(mux.Open(2, dst4, uint16(port), 40001))

	deadline := time.After(5 * time.Second)
	for {
		if link.count(mux.TypeReset) > 0 {
			return // success: refused dial produced a RESET
		}
		select {
		case <-deadline:
			t.Fatal("gateway never sent RESET for a refused dial")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// collectStreamData drains the link, feeding CREDIT/CLOSE bookkeeping is not
// needed here, and accumulates DATA payload bytes for sid until want bytes have
// arrived or the context/timeout fires.
func collectStreamData(ctx context.Context, t *testing.T, link *testLink, sid uint16, want int) []byte {
	t.Helper()
	var buf []byte
	timeout := time.After(8 * time.Second)
	for len(buf) < want {
		select {
		case <-ctx.Done():
			t.Fatalf("context done with %d/%d bytes", len(buf), want)
		case <-timeout:
			t.Fatalf("timed out with %d/%d bytes", len(buf), want)
		case msg := <-link.out:
			m, err := mux.Decode(msg)
			if err != nil {
				continue
			}
			if m.Type == mux.TypeData && m.SID == sid {
				buf = append(buf, m.Payload...)
			}
		}
	}
	return buf
}
